// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package bluge

import (
	"fmt"
	"reflect"
	"runtime"
	"testing"

	"github.com/fy0/bluge/index/mergeplan"
	"github.com/fy0/bluge/search"
	"github.com/fy0/bluge/search/similarity"
)

func TestParallelTopN(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(4))
	cfg := DefaultConfig(t.TempDir()).WithSearchParallelism(4)
	cfg.indexConfig.MinSegmentsForInMemoryMerge = 100
	cfg.indexConfig.MergePlanOptions.CalcBudget = func(int64, int64, *mergeplan.Options) int { return 100 }
	w, err := OpenWriter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	id := func(n int) string { return fmt.Sprintf("文档-%05d", 30000-n) }
	const width = 4903
	for s := range 4 {
		b := NewBatch()
		for j := range width {
			n := s*width + j
			body := "alpha"
			if n%2 == 0 {
				body += " beta"
			}
			// One long list, one singleton, two empty segments.
			if s == 0 || s == 2 && j == 0 {
				body += " gamma gamma"
			}
			if j == 1 || n%701 == 0 {
				body += " rare"
			}
			b.Insert(NewDocument(id(n)).AddField(NewTextField("body", body)).
				AddField(NewKeywordField("tag", "same")))
		}
		if err := w.Batch(b); err != nil {
			t.Fatal(err)
		}
	}
	b := NewBatch()
	for _, n := range []int{0, width - 1, width, width*3 + 1} {
		b.Delete(Identifier(id(n)))
	}
	b.Update(Identifier(id(27)), NewDocument(id(27)).AddField(NewTextField("body", "beta gamma")))
	if err := w.Batch(b); err != nil {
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
	for name, reader := range map[string]*Reader{"open": r, "writer": wr} {
		t.Run(name, func(t *testing.T) { checkParallelTopN(t, reader, cfg) })
	}
}

func checkParallelTopN(t *testing.T, r *Reader, cfg Config) {
	t.Helper()
	tie := NewTermQuery("same").SetField("tag")
	group := NewMatchQuery("alpha beta gamma").SetField("body").SetMinShould(2).SetBoost(1.25)
	nested := NewBooleanQuery().AddShould(group, tie).SetMinShould(2)
	order := []string{"-_score", "_id"}
	check := func(t *testing.T, config Config, req *TopNSearch, parallel bool) {
		t.Helper()
		ref := config
		ref.DefaultSimilarity = noImpactSimilarity{config.DefaultSimilarity}
		want, full, _ := collectRankedHits(t, r, ref, req)
		got, stats, c := collectRankedHits(t, r, config, req)
		if (c.Partitions() >= 2) != parallel || !reflect.DeepEqual(got, want) ||
			stats.Count() != full.Count() || stats.CountIsExact() != full.CountIsExact() ||
			stats.Metric("max_score") != full.Metric("max_score") {
			t.Fatalf("%T partitions=%d got=%d/%d want=%d/%d hits equal=%t", req.Query(), c.Partitions(),
				len(got), stats.Count(), len(want), full.Count(), reflect.DeepEqual(got, want))
		}
	}
	for _, sim := range []search.Similarity{similarity.NewBM25Similarity(), similarity.NewBleveBM25Similarity()} {
		config := cfg
		config.DefaultSimilarity = sim
		for _, q := range []Query{tie, group, nested} {
			for _, keys := range [][]string{{"-_score"}, order, {"-_score", "-_id"}} {
				req := NewTopNSearch(13, q).SetFrom(7).SortBy(keys).WithStandardAggregations()
				check(t, config, req, q != tie || len(keys) == 2)
			}
		}
	}
	req := NewTopNSearch(10, nested).SortBy(order).WithStandardAggregations()
	check(t, cfg, req.WithTotalHitsThreshold(51), true)
	check(t, cfg.WithSearchParallelism(1), req, false)
	check(t, cfg.WithSearchStartFunc(func(uint64) error { return nil }), req, false)
	check(t, cfg, NewTopNSearch(10, nested).SetFrom(247).WithStandardAggregations(), false)
	check(t, cfg, NewTopNSearch(10, group).SortBy(order), true)
	mixed := NewMatchQuery("alpha rare").SetField("body")
	check(t, cfg, NewTopNSearch(10, mixed).SortBy(order).WithStandardAggregations(), true)
	want := scalingSearch(r, req.WithTotalHitsThreshold(0))
	t.Run("shared", func(t *testing.T) {
		for j := range 8 {
			t.Run(fmt.Sprint(j), func(t *testing.T) {
				t.Parallel()
				for range 3 {
					if got := scalingSearch(r, req); got != want {
						t.Fatalf("concurrent result mismatch: %v vs %v", got, want)
					}
				}
			})
		}
	})
}
