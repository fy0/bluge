// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package bluge

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/fy0/bluge/index/mergeplan"
	"github.com/fy0/bluge/search"
	"github.com/fy0/bluge/search/similarity"
)

func TestDenseTopNAcrossSegments(t *testing.T) {
	cfg := DefaultConfig(t.TempDir())
	cfg.indexConfig.MinSegmentsForInMemoryMerge = 100
	cfg.indexConfig.MergePlanOptions.CalcBudget = func(int64, int64, *mergeplan.Options) int { return 100 }
	w, err := OpenWriter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	id := func(i int) string { return fmt.Sprintf("%05d-文档", 8000-i) }
	// Non-aligned segments include an empty list, one hit, a deleted doc,
	// and both short and multi-byte frequency/norm encodings.
	for s := range 4 {
		batch := NewBatch()
		for n := range 1031 {
			i := s*1031 + n
			text := "alpha"
			if i%2 == 0 {
				text += " beta"
			}
			if i%3 != 0 {
				text += " gamma"
			}
			if s == 2 && n == 0 || s != 1 && s != 2 && i%4 != 0 {
				text += " delta"
			}
			if i%47 == 0 {
				text += strings.Repeat(" gamma", 155)
			}
			batch.Insert(NewDocument(id(i)).AddField(NewTextField("body", text)))
		}
		if err := w.Batch(batch); err != nil {
			t.Fatal(err)
		}
	}
	b := NewBatch()
	for _, i := range []int{67, 1023, 1031, 2548, 4123} {
		b.Delete(Identifier(id(i)))
	}
	if err := w.Batch(b); err != nil {
		t.Fatal(err)
	}
	check := func(r *Reader) {
		t.Helper()
		defer r.Close()
		for _, sim := range []search.Similarity{similarity.NewBM25Similarity(), similarity.NewBleveBM25Similarity()} {
			fast := cfg
			fast.DefaultSimilarity = sim
			slow := cfg
			slow.DefaultSimilarity = noImpactSimilarity{sim}
			and := NewMatchQuery("alpha beta gamma").SetField("body").SetOperator(MatchQueryOperatorAnd)
			min3 := NewMatchQuery("alpha beta gamma delta").SetField("body").SetMinShould(3).SetBoost(1.55)
			or := NewMatchQuery("alpha delta").SetField("body")
			for _, q := range []Query{min3, and, NewBooleanQuery().AddShould(and, min3, or).SetMinShould(2)} {
				for _, order := range [][]string{{"-_score"}, {"-_score", "_id"}, {"-_score", "-_id"}} {
					req := NewTopNSearch(75, q).SetFrom(20).SortBy(order).WithStandardAggregations()
					got, stats, c := collectRankedHits(t, r, fast, req)
					want, full, _ := collectRankedHits(t, r, slow, req)
					if c.TotalCandidates() == 0 || len(got) != 75 || !reflect.DeepEqual(got, want) ||
						stats.Count() != full.Count() || stats.Metric("max_score") != full.Metric("max_score") {
						t.Fatalf("query %T order %v: candidates %d, got %d/%d want %d/%d", q, order, c.TotalCandidates(), len(got), stats.Count(), len(want), full.Count())
					}
				}
			}
		}
	}
	r, err := w.Reader()
	if err != nil {
		t.Fatal(err)
	}
	check(r)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	r, err = OpenReader(cfg)
	if err != nil {
		t.Fatal(err)
	}
	check(r)
}

func TestBlockMaxEssentialTerms(t *testing.T) {
	cfg := InMemoryOnlyConfig()
	w, err := OpenWriter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	b := NewBatch()
	for i := range 640 {
		body := "alpha"
		if i%4 == 0 {
			body += " beta"
		}
		b.Insert(NewDocument(fmt.Sprintf("%05d", 640-i)).AddField(NewTextField("body", body)))
	}
	if err := w.Batch(b); err != nil {
		t.Fatal(err)
	}
	r, err := w.Reader()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	q := NewBooleanQuery().AddShould(NewTermQuery("alpha").SetField("body"),
		NewTermQuery("beta").SetField("body").SetBoost(20)).SetMinShould(1)
	req := NewTopNSearch(10, q).SortBy([]string{"-_score", "_id"}).WithStandardAggregations()
	slow := cfg
	slow.DefaultSimilarity = noImpactSimilarity{cfg.DefaultSimilarity}
	want, _, _ := collectRankedHits(t, r, slow, req)
	got, stats, c := collectRankedHits(t, r, cfg, req)
	if !reflect.DeepEqual(want, got) || stats.Count() != 640 || c.ScoredCandidates() >= 250 {
		t.Fatalf("count %d, scored %d, expected only the first block and high-impact hits", stats.Count(), c.ScoredCandidates())
	}
}

func TestDensePruneExactCountAndTies(t *testing.T) {
	const n = 4096
	cfg := InMemoryOnlyConfig().WithPostingCacheBytes(1 << 20)
	w, err := OpenWriter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	b := NewBatch()
	for i := range n {
		text := "alpha"
		if i%4 == 0 {
			text += " beta"
		}
		if i%3 != 0 {
			text += " gamma"
		}
		b.Insert(NewDocument(fmt.Sprintf("%04d", n-i)).AddField(NewTextField("body", text)))
	}
	if err := w.Batch(b); err != nil {
		t.Fatal(err)
	}
	r, err := w.Reader()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	alpha := NewTermQuery("alpha").SetField("body")
	beta := NewTermQuery("beta").SetField("body").SetBoost(20)
	gamma := NewTermQuery("gamma").SetField("body")
	and := NewBooleanQuery().AddMust(beta, gamma)
	or := NewBooleanQuery().AddShould(alpha, beta, gamma).SetMinShould(1)
	slow := cfg
	slow.DefaultSimilarity = noImpactSimilarity{cfg.DefaultSimilarity}
	// An AND must never publish a filtered beta or gamma list for the
	// next OR. The decreasing IDs keep replacing earlier equal scores.
	for _, q := range []Query{and, or, and, or} {
		req := NewTopNSearch(13, q).SetFrom(5).SortBy([]string{"-_score", "_id"}).WithStandardAggregations()
		want, ref, _ := collectRankedHits(t, r, slow, req)
		got, stats, c := collectRankedHits(t, r, cfg, req)
		if !stats.CountIsExact() || stats.Count() != ref.Count() || !reflect.DeepEqual(got, want) ||
			stats.Metric("max_score") != ref.Metric("max_score") || c.TotalCandidates() == 0 {
			t.Fatalf("count %d/%d, hits equal %v", stats.Count(), ref.Count(), reflect.DeepEqual(got, want))
		}
		if q == or && (stats.Count() != n || c.ScoredCandidates() >= n/2 || r.reader.PostingCacheBytes() == 0) {
			t.Fatalf("count %d, scored %d, cached bytes %d", stats.Count(), c.ScoredCandidates(), r.reader.PostingCacheBytes())
		}
	}
}
