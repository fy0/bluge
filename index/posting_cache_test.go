// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package index

import (
	"context"
	"errors"
	"math"
	"strconv"
	"testing"
)

func TestPostingCacheEligibilityAndRetry(t *testing.T) {
	cfg := InMemoryOnlyConfig().WithNormCalc(func(string, int) float32 { return math.Float32frombits(1) })
	cfg.PostingCacheBytes = 1 << 20
	w, err := OpenWriter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	b := NewBatch()
	for i := range 1024 {
		b.Insert(&FakeDocument{
			NewFakeField("_id", strconv.Itoa(i), true, false, false),
			NewFakeField("body", "test", false, false, false),
		})
	}
	if err := w.Batch(b); err != nil {
		t.Fatal(err)
	}
	s, err := w.Reader()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	term := []byte("test")
	it, err := s.PostingsIterator(term, "body", true, true, false)
	if err != nil {
		t.Fatal(err)
	}
	defer it.Close()
	p := it.(*postingsIterator)
	r := p.PostingBatchReader().(postingBatchReader)
	size := s.Size()
	decline := func(owner *Snapshot) {
		t.Helper()
		v, err := r.ScoringColumn(context.Background(), owner, "test")
		if err != nil || v.Valid() || s.PostingCacheBytes() != 0 {
			t.Fatalf("unexpected load: valid=%t err=%v bytes=%d", v.Valid(), err, s.PostingCacheBytes())
		}
	}
	decline(&Snapshot{})
	copy(term, "fake")
	decline(s)
	copy(term, "test")
	p.intersected = true
	decline(s)
	p.intersected = false

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	v, err := r.ScoringColumn(ctx, s, "test")
	if !errors.Is(err, context.Canceled) || v.Valid() || s.PostingCacheBytes() != 0 {
		t.Fatalf("canceled load: valid=%t err=%v bytes=%d", v.Valid(), err, s.PostingCacheBytes())
	}
	var charged uint64
	for i := range 2 {
		v, err = r.ScoringColumn(context.Background(), s, "test")
		if err != nil || !v.Valid() {
			t.Fatalf("load %d: valid=%t err=%v", i, v.Valid(), err)
		}
		if f, n := v.Value(1023); f != 1 || n != 1 {
			t.Fatalf("last posting: freq=%d norm=%d", f, n)
		}
		if i == 0 {
			charged = s.PostingCacheBytes()
		}
		if charged == 0 || charged > cfg.PostingCacheBytes || s.PostingCacheBytes() != charged || s.Size()-size != int(charged) {
			t.Fatalf("load %d: bytes=%d first=%d size delta=%d", i, s.PostingCacheBytes(), charged, s.Size()-size)
		}
	}
	if hit, err := it.Next(); err != nil || hit == nil || hit.Number() != 0 {
		t.Fatalf("load consumed the original iterator: hit=%v err=%v", hit, err)
	}
}
