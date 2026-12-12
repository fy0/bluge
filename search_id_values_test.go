// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package bluge

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// A 1024-row chunk with long IDs exceeds the compact cache's uint16
// offsets. A result from the first chunk must survive decoding the second.
func TestOversizedIDValuesRetained(t *testing.T) {
	cfg := InMemoryOnlyConfig()
	w, err := OpenWriter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	b := NewBatch()
	key := func(i int) string { return fmt.Sprintf("%s/%04d", strings.Repeat("x", 80), i) }
	for i := range 2048 {
		b.Insert(NewDocument(key(i)).AddField(NewKeywordField("tag", "same")))
	}
	if err := w.Batch(b); err != nil {
		t.Fatal(err)
	}
	r, err := w.Reader()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	req := NewTopNSearch(1, NewTermQuery("same").SetField("tag")).SortBy([]string{"-_score", "_id"})
	it, err := r.Search(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	m, err := it.Next()
	if err != nil || m == nil || m.Number != 0 || string(m.SortValue[1]) != key(0) {
		t.Fatalf("invalid top hit %v, %v", m, err)
	}
	if values := m.DocValues("_id"); len(values) != 1 || string(values[0]) != key(0) {
		t.Fatalf("retained ID %q, want %q", values, key(0))
	}
}
