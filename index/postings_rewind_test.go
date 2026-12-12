package index

import (
	"fmt"
	"testing"

	"github.com/fy0/bluge/segment"
)

func TestBatchPostingsRewindAndShallow(t *testing.T) {
	cfg := InMemoryOnlyConfig().WithNormCalc(func(string, int) float32 { return 1 })
	cfg.MinSegmentsForInMemoryMerge = 100
	idx, err := OpenWriter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	for s := range 2 {
		b := NewBatch()
		for n := range 200 {
			id := fmt.Sprintf("doc-%d", 200*s+n)
			b.Update(testIdentifier(id), &FakeDocument{
				NewFakeField("_id", id, true, false, false),
				NewFakeField("name", "test", false, false, true),
			})
		}
		if err := idx.Batch(b); err != nil {
			t.Fatal(err)
		}
	}
	r, err := idx.Reader()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	it, err := r.PostingsIterator([]byte("test"), "name", true, true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	batches := it.(*postingsIterator).PostingBatchReader()
	if batches == nil {
		t.Fatal("no batch reader")
	}
	if _, _, ok, err := it.(*postingsIterator).AdvanceShallow(300); !ok || err != nil {
		t.Fatalf("shallow seek: %t %v", ok, err)
	}
	var dst [59]segment.RawPosting
	var want uint64
	for {
		n, err := batches.NextBatch(dst[:])
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
		for _, v := range dst[:n] {
			if v.Number != want || v.Frequency != 1 {
				t.Fatalf("posting %d: %+v", want, v)
			}
			want++
		}
	}
	if want != 400 {
		t.Fatalf("read %d postings", want)
	}
	h, err := it.Advance(199)
	if err != nil || h == nil || h.Number() != 199 {
		t.Fatalf("rewind: %v %v", h, err)
	}
	n, err := batches.NextBatch(dst[:])
	if err != nil || n == 0 || dst[0].Number != 200 {
		t.Fatalf("after rewind: %d %+v %v", n, dst[0], err)
	}
}

func TestPostingsRewindDoesNotRecycleLiveIterator(t *testing.T) {
	cfg := InMemoryOnlyConfig().WithNormCalc(func(string, int) float32 { return 1 })
	idx, err := OpenWriter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	b := NewBatch()
	for _, id := range []string{"a", "b"} {
		b.Update(testIdentifier(id), &FakeDocument{
			NewFakeField("_id", id, true, false, false),
			NewFakeField("name", "test", false, false, true),
		})
	}
	if err := idx.Batch(b); err != nil {
		t.Fatal(err)
	}
	r, err := idx.Reader()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	it, err := r.PostingsIterator([]byte("test"), "name", false, false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	for _, n := range []uint64{1, 0} {
		hit, err := it.Advance(n)
		if err != nil || hit == nil || hit.Number() != n {
			t.Fatalf("advance %d: got %v, err %v", n, hit, err)
		}
	}
	other, err := r.PostingsIterator([]byte("missing"), "name", false, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if it == other {
		t.Fatal("rewound iterator reused while still in use")
	}
	defer other.Close()
	hit, err := it.Next()
	if err != nil || hit == nil || hit.Number() != 1 {
		t.Fatalf("lost next document after rewind: got %v, err %v", hit, err)
	}
}
