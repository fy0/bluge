// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package index

import (
	"testing"

	"github.com/fy0/bluge/segment"
)

func TestPostingsPartitionBoundsAndReuse(t *testing.T) {
	cfg := InMemoryOnlyConfig().WithNormCalc(func(string, int) float32 { return 1 })
	cfg.MinSegmentsForInMemoryMerge = 100
	noFileMerging(&cfg)
	w, err := OpenWriter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	// Five single-document segments. The middle one has no body field.
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		if id == "c" {
			updateOneDoc(t, w, id)
		} else if err := w.Batch(retryTestBatch(id)); err != nil {
			t.Fatal(err)
		}
	}
	r, err := w.Reader()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	open := func() *postingsIterator {
		it, err := r.PostingsIterator([]byte("common"), "body", true, true, false)
		if err != nil {
			t.Fatal(err)
		}
		return it.(*postingsIterator)
	}
	owner := open()
	if owner.PartitionCount(r) != 5 || owner.PartitionCount(&Snapshot{}) != 0 || owner.PartitionWeight(2) != 0 {
		t.Fatal("wrong partition eligibility or missing term weight")
	}
	if empty := owner.Partition(2, 3); empty.Count() != 0 {
		t.Fatal("partition counted the first segment instead of the empty middle segment")
	}
	middle := owner.Partition(1, 4).(*partitionIterator)
	if middle.Count() != 2 || middle.PartitionCount(r) != 0 {
		t.Fatal("unexpected view count or nested partition")
	}
	for _, target := range []uint64{0, 2} {
		end, impacts, ok, err := middle.AdvanceShallow(target)
		if err != nil || !ok || end != target+1 || len(impacts) != 0 {
			t.Fatalf("shallow %d: got end=%d impacts=%v ok=%t err=%v", target, end, impacts, ok, err)
		}
	}
	if _, _, ok, err := middle.AdvanceShallow(4); err != nil || ok {
		t.Fatalf("shallow crossed upper bound: %t %v", ok, err)
	}
	if hit, err := middle.Advance(0); err != nil || hit == nil || hit.Number() != 1 {
		t.Fatalf("lower bound: %v %v", hit, err)
	}
	if _, err := middle.Advance(1); err == nil {
		t.Fatal("borrowed iterator rewound")
	}
	var buf [4]segment.RawPosting
	batch := middle.PostingBatchReader()
	if n, err := batch.NextBatch(buf[:]); err != nil || n != 1 || buf[0].Number != 3 {
		t.Fatalf("crossing empty segment: %d %v %v", n, buf, err)
	}
	if n, err := batch.NextBatch(buf[:]); err != nil || n != 0 {
		t.Fatalf("batch crossed upper bound: %d %v", n, err)
	}
	if hit, err := middle.Advance(4); err != nil || hit != nil {
		t.Fatalf("seek crossed upper bound: %v %v", hit, err)
	}
	if middle.Count() != 2 || owner.Count() != 4 {
		t.Fatal("advancing a partition changed the original live term counts")
	}
	if err := middle.Close(); err != nil {
		t.Fatal(err)
	}

	// Closing a view must neither publish the owner nor consume its neighbors.
	other := open()
	if owner == other {
		t.Fatal("owner recycled while still borrowed")
	}
	defer other.Close()
	for _, j := range []int{0, 4} {
		view := owner.Partition(j, j+1)
		if hit, err := view.Next(); err != nil || hit == nil || hit.Number() != uint64(j) {
			t.Fatalf("neighbor %d: %v %v", j, hit, err)
		}
		if hit, err := view.Next(); err != nil || hit != nil {
			t.Fatalf("neighbor %d leaked %v %v", j, hit, err)
		}
		if err := view.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	again := open()
	defer again.Close()
	if again != owner || again.Count() != 4 {
		t.Fatal("owner not returned intact to the pool")
	}
	for _, target := range []uint64{4, 0} {
		if hit, err := again.Advance(target); err != nil || hit == nil || hit.Number() != target || again.PartitionCount(r) != 0 {
			t.Fatalf("reused owner seek %d: %v %v", target, hit, err)
		}
	}
}
