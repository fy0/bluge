// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package bluge

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/fy0/bluge/index/mergeplan"
	"github.com/fy0/bluge/internal/scoreblock"
	"github.com/fy0/bluge/search"
	"github.com/fy0/bluge/search/aggregations"
)

func TestPostingCacheSnapshots(t *testing.T) {
	const n, budget = 2242, 1 << 20
	cfg := DefaultConfig(t.TempDir())
	cfg.indexConfig.MinSegmentsForInMemoryMerge = 100
	cfg.indexConfig.MergePlanOptions.CalcBudget = func(int64, int64, *mergeplan.Options) int { return 100 }
	w, err := OpenWriter(cfg.WithPostingCacheBytes(budget))
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	id := func(i int) string { return fmt.Sprintf("key-%04d", n-i) }
	// Non-aligned segment boundaries exercise both partial and shared words.
	for start := 0; start < n; start += n / 2 {
		b := NewBatch()
		for i := start; i < start+n/2; i++ {
			body, wide := "alpha", "alpha"
			if i%2 == 0 {
				body += " beta"
			}
			if i == n-1 {
				wide = strings.Repeat("alpha ", 300)
			}
			d := NewDocument(id(i)).AddField(NewTextField("body", body)).AddField(NewTextField("wide", wide))
			if i%3 == 0 {
				d.AddField(NewKeywordField("title", "alpha"))
			}
			b.Insert(d)
		}
		if err := w.Batch(b); err != nil {
			t.Fatal(err)
		}
	}
	open := func(r *Reader, err error) *Reader {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = r.Close() })
		return r
	}
	beta := NewTermQuery("beta").SetField("body")
	q := NewBooleanQuery().AddShould(beta, NewTermQuery("alpha").SetField("body"),
		NewTermQuery("alpha").SetField("title")).SetMinShould(1)
	column := scoreblock.Bytes(n)
	for _, tc := range []struct {
		name string
		cfg  Config
		cols uint64
	}{
		{"default", cfg, 0},
		{"small", cfg.WithPostingCacheBytes(column - 1), 0},
		{"mixed", cfg.WithPostingCacheBytes(column + 512), 1},
		{"full", cfg.WithPostingCacheBytes(budget), 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := OpenReader(tc.cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			checkPostingCache(t, r, q, n, tc.name == "full")
			used := r.reader.PostingCacheBytes()
			if used > tc.cfg.indexConfig.PostingCacheBytes || used < tc.cols*column || used >= (tc.cols+1)*column {
				t.Fatalf("expected %d columns, charged %d bytes", tc.cols, used)
			}
			if tc.name == "full" {
				// One late frequency overflows a byte. Only the negative
				// cache entry survives, and beta stays readable throughout.
				wide := NewBooleanQuery().AddShould(beta, NewTermQuery("alpha").SetField("wide"))
				checkPostingCache(t, r, wide, n, false)
				if got := r.reader.PostingCacheBytes(); got <= used || got >= used+column {
					t.Fatalf("oversized frequency charged %d bytes after %d", got, used)
				}
			}
			if err := r.Close(); err != nil || r.reader.PostingCacheBytes() != 0 {
				t.Fatalf("closing independent reader retained cache or failed: %v", err)
			}
		})
	}
	old := open(w.Reader())
	checkPostingCache(t, old, q, n, false)
	charged := old.reader.PostingCacheBytes()
	b := NewBatch()
	b.Delete(Identifier(id(n - 4)))
	b.Update(Identifier(id(63)), NewDocument(id(63)))
	if err := w.Batch(b); err != nil {
		t.Fatal(err)
	}
	for _, r := range []*Reader{open(w.Reader()), open(OpenReader(cfg.WithPostingCacheBytes(budget)))} {
		if r.reader.PostingCacheBytes() != 0 {
			t.Fatal("new snapshot inherited old postings")
		}
		checkPostingCache(t, r, q, n-2, false)
		if r.reader.PostingCacheBytes() < 3*column {
			t.Fatal("new snapshot did not build columns")
		}
	}
	checkPostingCache(t, old, q, n, false)
	if charged < 3*column || old.reader.PostingCacheBytes() != charged {
		t.Fatal("old reader lost its cached columns")
	}
}

func checkPostingCache(t *testing.T, r *Reader, q Query, total uint64, concurrent bool) {
	t.Helper()
	request := func() *TopNSearch {
		return NewTopNSearch(10, q).SetFrom(3).SortBy([]string{"-_score", "_id"}).WithStandardAggregations()
	}
	ref := request()
	ref.AddAggregation("all", aggregations.NewTermsAggregation(search.Field("title"), 1))
	want, stats, _ := collectRankedHits(t, r, r.config, ref)
	check := func(t *testing.T) {
		got, s, c := collectRankedHits(t, r, r.config, request())
		if c.TotalCandidates() == 0 || !s.CountIsExact() || s.Count() != total || stats.Count() != total ||
			s.Metric("max_score") != stats.Metric("max_score") || !reflect.DeepEqual(got, want) {
			t.Fatalf("count %d/%d, ordered page equal %t", s.Count(), stats.Count(), reflect.DeepEqual(got, want))
		}
	}
	if concurrent {
		t.Run("cold", func(t *testing.T) {
			for i := range 6 {
				t.Run(fmt.Sprint(i), func(t *testing.T) {
					t.Parallel()
					check(t)
				})
			}
		})
	}
	check(t)
	check(t)
}
