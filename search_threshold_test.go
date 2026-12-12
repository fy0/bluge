// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package bluge

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/fy0/bluge/search/aggregations"
)

func TestTotalHitsThreshold(t *testing.T) {
	cfg := InMemoryOnlyConfig()
	w, err := OpenWriter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	b := NewBatch()
	for i := range 2048 {
		text := "alpha beta"
		if i >= 64 && i < 1984 {
			text += strings.Repeat(" padding", 25)
		}
		b.Insert(NewDocument(fmt.Sprintf("id-%04d", 2048-i)).AddField(NewTextField("body", text)))
	}
	if err := w.Batch(b); err != nil {
		t.Fatal(err)
	}
	r, err := w.Reader()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for _, query := range []Query{NewMatchQuery("alpha beta").SetField("body"), NewTermQuery("alpha").SetField("body")} {
		req := NewTopNSearch(10, query).SortBy([]string{"-_score", "_id"}).SetFrom(2)
		slow := cfg
		slow.DefaultSimilarity = noImpactSimilarity{cfg.DefaultSimilarity}
		want, full, _ := collectRankedHits(t, r, slow, req.WithStandardAggregations())
		if !full.CountIsExact() || full.Count() != 2048 {
			t.Fatalf("original count %d", full.Count())
		}
		for _, limit := range []uint64{1, 64, 65, 128, 2047, 2048, 2049, 0} {
			req.WithTotalHitsThreshold(limit).WithStandardAggregations()
			for _, config := range []Config{cfg, slow} {
				got, stats, _ := collectRankedHits(t, r, config, req)
				exact := limit == 0 || limit >= 2048
				expected := limit
				if exact {
					expected = 2048
				}
				if !reflect.DeepEqual(got, want) || stats.CountIsExact() != exact || stats.Count() != expected ||
					stats.Metric("max_score") != full.Metric("max_score") {
					t.Fatalf("limit %d count %d exact %t", limit, stats.Count(), stats.CountIsExact())
				}
			}
		}
		req.WithTotalHitsThreshold(10)
		req.AddAggregation("all", aggregations.CountMatches())
		_, stats, _ := collectRankedHits(t, r, cfg, req)
		if stats.CountIsExact() || stats.Count() != 10 || stats.Metric("all") != 2048 {
			t.Fatal("truncated an independent counter")
		}
	}
	for _, size := range []int{0, 10} {
		req := NewTopNSearch(size, NewTermQuery("absent").SetField("body")).WithTotalHitsThreshold(1)
		_, bucket, _ := collectRankedHits(t, r, cfg, req)
		if !bucket.CountIsExact() || bucket.Count() != 0 {
			t.Fatal("zero hits must be exact")
		}
	}
}
