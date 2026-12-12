// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package bluge

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/fy0/bluge/index/mergeplan"
	"github.com/fy0/bluge/search"
	"github.com/fy0/bluge/search/aggregations"
)

func TestIDOrderAgainstPerHitTraversal(t *testing.T) {
	cfg := DefaultConfig(t.TempDir())
	cfg.indexConfig.MinSegmentsForInMemoryMerge = 100
	cfg.indexConfig.MergePlanOptions.CalcBudget = func(int64, int64, *mergeplan.Options) int { return 100 }
	w, err := OpenWriter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	key := func(i int) string { return fmt.Sprintf("编号-%06d", i) }
	for j := range 3 {
		b := NewBatch()
		for i := range 1217 {
			n := i
			if j == 1 {
				n = 1216 - i
			}
			body := "alpha"
			if i%79 == 0 {
				body += " alpha"
			}
			doc := NewDocument(key(j*1217 + n)).AddField(NewKeywordField("tag", "same")).AddField(NewTextField("body", body))
			if i%5 == 1 {
				doc.AddField(NewKeywordField("extra", "high"))
			}
			b.Insert(doc)
		}
		if err := w.Batch(b); err != nil {
			t.Fatal(err)
		}
	}
	b := NewBatch()
	for n := 0; n < 3651; n += 13 {
		b.Delete(Identifier(key(n)))
	}
	b.Update(Identifier(key(17)), NewDocument(key(17)).AddField(NewKeywordField("tag", "same")))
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
	for _, reader := range []*Reader{wr, r} {
		checkIDRuns(t, reader, cfg)
	}
}

func TestDenseCutoffCountsAndLaterWinners(t *testing.T) {
	const n = 2048
	cfg := DefaultConfig(t.TempDir())
	w, err := OpenWriter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	b := NewBatch()
	for i := range n {
		d := NewDocument(fmt.Sprintf("row-%04d", i)).AddField(NewKeywordField("tag", "all"))
		// Let all rows tie through the initial WAND sample so its
		// essential-clause optimization cannot skip lower scores yet.
		if i < n/2 || i%2 == 1 {
			d.AddField(NewKeywordField("kind", "odd"))
		}
		if i == n-2 {
			d.AddField(NewKeywordField("last", "best"))
		}
		b.Insert(d)
	}
	if err := w.Batch(b); err != nil {
		t.Fatal(err)
	}
	r, err := w.Reader()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	q := NewBooleanQuery().AddShould(NewTermQuery("all").SetField("tag"),
		NewTermQuery("odd").SetField("kind"), NewTermQuery("best").SetField("last")).SetMinShould(1)
	req := NewTopNSearch(10, q).SortBy([]string{"-_score", "-_id"}).WithStandardAggregations()
	got, stats, c := collectRankedHits(t, r, cfg, req)
	// Low-scoring rows interrupt a stream of improving ID ties. A better
	// score near the end must still beat them, and every score counts.
	req.AddAggregation("all", aggregations.NewTermsAggregation(search.Field("tag"), 1))
	want, ref, _ := collectRankedHits(t, r, cfg, req)
	if stats.Count() != n || c.ScoredCandidates() != n || !reflect.DeepEqual(got, want) ||
		stats.Metric("max_score") != ref.Metric("max_score") || len(got) != 10 ||
		string(got[0].keys[1]) != "row-2046" || string(got[1].keys[1]) != "row-2047" {
		t.Fatalf("count %d, scored %d, hits %v", stats.Count(), c.ScoredCandidates(), got)
	}
}

func checkIDRuns(t *testing.T, r *Reader, cfg Config) {
	t.Helper()
	all := NewTermQuery("same").SetField("tag")
	boost := NewTermQuery("high").SetField("extra").SetBoost(3)
	ordinary := cfg
	ordinary.DefaultSimilarity = noImpactSimilarity{cfg.DefaultSimilarity}
	for _, q := range []Query{all, NewTermQuery("alpha").SetField("body"), NewBooleanQuery().AddShould(all, boost)} {
		for _, dir := range []string{"_id", "-_id"} {
			order := []string{"-_score", dir}
			ref := NewTopNSearch(75, q).SortBy(order).WithStandardAggregations()
			// Disable both the Raw and the ordinary secondary-key shortcuts.
			ref.AddAggregation("all", aggregations.NewTermsAggregation(search.Field("tag"), 1))
			want, stats, _ := collectRankedHits(t, r, ordinary, ref)
			for _, k := range []int{1, 17, 64, 65} {
				skip := k / 3
				req := NewTopNSearch(k-skip, q).SetFrom(skip).SortBy(order).WithStandardAggregations()
				got, summary, c := collectRankedHits(t, r, cfg, req)
				if !reflect.DeepEqual(got, want[skip:k]) || summary.Count() != stats.Count() ||
					summary.Metric("max_score") != stats.Metric("max_score") || c.IDComparisons() == 0 {
					t.Fatalf("%T %s k=%d hits equal=%t count=%d comparisons=%d", q, dir, k,
						reflect.DeepEqual(got, want[skip:k]), summary.Count(), c.IDComparisons())
				}
				if q == all && (c.IDValuesLoaded() != uint64(k) || c.IDBlocksSkipped() == 0) {
					t.Fatalf("k=%d loads=%d skips=%d", k, c.IDValuesLoaded(), c.IDBlocksSkipped())
				}
			}
		}
	}
	req := NewTopNSearch(10, all).SortBy([]string{"-_score", "-_id"})
	for range 2 {
		it, err := r.Search(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		m, err := it.Next()
		if err != nil || m == nil || len(m.DocValues("_id")) != 1 || string(m.DocValues("_id")[0]) != "编号-003650" {
			t.Fatalf("missing winner %v, %v", m, err)
		}
		m.DocValues("_id")[0][0] = 'X'
		if string(m.SortValue[1]) != "编号-003650" {
			t.Fatal("ID DocValues alias the retained sort key")
		}
		m.SortValue[1][1] = 'Y'
	}
}
