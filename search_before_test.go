// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package bluge

import (
	"fmt"
	"reflect"
	"testing"
)

func TestBeforeRequestReuse(t *testing.T) {
	cfg := DefaultConfig(t.TempDir())
	w, err := OpenWriter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	batch := NewBatch()
	for _, id := range []string{"c", "a", "d", "b", "e"} {
		batch.Insert(NewDocument(id).AddField(NewTextField("body", "alpha")))
	}
	if err := w.Batch(batch); err != nil {
		t.Fatal(err)
	}
	wr, err := w.Reader()
	if err != nil {
		t.Fatal(err)
	}
	defer wr.Close()
	r, err := OpenReader(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	q := NewTermQuery("alpha").SetField("body")
	all := NewTopNSearch(5, q).SortBy([]string{"-_score", "_id"}).WithStandardAggregations()
	hits, stats, _ := collectRankedHits(t, r, cfg, all)
	if len(hits) != 5 {
		t.Fatalf("got %d hits, want 5", len(hits))
	}
	req := NewTopNSearch(2, q).SortByCustom(all.SortOrder()).Before(hits[3].keys).WithStandardAggregations()
	check := func(t *testing.T, reader *Reader) {
		t.Helper()
		got, bucket, _ := collectRankedHits(t, reader, cfg, req)
		if !reflect.DeepEqual(got, hits[1:3]) || bucket.Count() != stats.Count() || bucket.Metric("max_score") != stats.Metric("max_score") {
			t.Fatalf("before d: got %+v, want %+v", got, hits[1:3])
		}
	}
	t.Run("repeated", func(t *testing.T) {
		check(t, r)
		check(t, r)
		check(t, wr)
	})
	t.Run("concurrent", func(t *testing.T) {
		for i := range 4 {
			t.Run(fmt.Sprint(i), func(t *testing.T) {
				t.Parallel()
				check(t, wr)
				check(t, r)
			})
		}
	})
}
