// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package bluge

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/fy0/bluge/search"
	"github.com/fy0/bluge/search/aggregations"
)

func ordinaryReader(t testing.TB, n int) *Reader {
	t.Helper()
	cfg := DefaultConfig(t.TempDir())
	w, err := OpenWriter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	b := NewBatch()
	for i := range n {
		key := fmt.Sprintf("note-%016x", uint64(i+1)*0x9e3779b97f4a7c15)
		d := NewDocument(key).AddField(NewKeywordField("tag", "same")).
			AddField(NewTextField("body", "match"+strings.Repeat(" pad", i%9)))
		if i%7 != 0 {
			d.AddField(NewKeywordField("group", "keep"))
		}
		b.Insert(d)
	}
	if err := w.Batch(b); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := OpenReader(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

func ordinaryRequests(t testing.TB, r *Reader, order []string) []*TopNSearch {
	t.Helper()
	same := NewTermQuery("same").SetField("tag")
	filtered := NewBooleanQuery().AddMust(same).AddFilter(NewTermQuery("keep").SetField("group"))
	tied := NewTopNSearch(10, filtered).SortBy(order).WithStandardAggregations()
	first := scalingSearch(r, tied)
	bound := &search.DocumentMatch{Score: first.hits[0].score}
	tied.SortOrder()[:1].Compute(bound)
	keys := [][]byte{bound.SortValue[0], []byte("note-8")}
	mixed := NewBooleanQuery().AddMust(NewTermQuery("match").SetField("body")).AddFilter(NewTermQuery("keep").SetField("group"))
	return []*TopNSearch{
		tied,
		NewTopNSearch(10, filtered).SortBy(order).After(keys).WithStandardAggregations(),
		NewTopNSearch(10, filtered).SortBy(order).Before(keys).WithStandardAggregations(),
		NewTopNSearch(10, mixed).SortBy(order).WithStandardAggregations(),
	}
}

func TestOrdinaryIDCutoff(t *testing.T) {
	r := ordinaryReader(t, 4097)
	for _, id := range []string{"_id", "-_id"} {
		for j, req := range ordinaryRequests(t, r, []string{"-_score", id}) {
			for _, size := range []int{3, 19} {
				req.n = size
				got, stats, c := collectRankedHits(t, r, r.config, req)
				// A per-hit aggregation keeps all candidates on the full path.
				req.AddAggregation("groups", aggregations.NewTermsAggregation(search.Field("group"), 2))
				want, full, _ := collectRankedHits(t, r, r.config, req)
				delete(req.Aggregations(), "groups")
				if c.TotalCandidates() != 0 || len(got) != size || !reflect.DeepEqual(got, want) ||
					stats.Count() != full.Count() || stats.Metric("max_score") != full.Metric("max_score") {
					t.Fatalf("%s query %d size %d count %d/%d hits equal %t", id, j, size, stats.Count(), full.Count(), reflect.DeepEqual(got, want))
				}
			}
		}
	}
}

func TestOrdinaryCutoffBoundaries(t *testing.T) {
	r := ordinaryReader(t, 147)
	q := NewBooleanQuery().AddMust(NewTermQuery("same").SetField("tag")).AddFilter(NewTermQuery("keep").SetField("group"))
	for _, keys := range [][]string{nil, {"_id"}, {"-_id"}, {"-_score", "_id"}, {"-_score", "-_id"}} {
		full := NewTopNSearch(147, q).SortBy(keys).WithStandardAggregations()
		full.AddAggregation("groups", aggregations.NewTermsAggregation(search.Field("group"), 2))
		want, stats, _ := collectRankedHits(t, r, r.config, full)
		if stats.Count() != 126 || len(want) != 126 {
			t.Fatalf("unexpected full traversal: %d hits, %d total", len(want), stats.Count())
		}
		for _, size := range []int{0, 5, 16} {
			req := func() *TopNSearch {
				return NewTopNSearch(size, q).SortBy(keys).WithStandardAggregations()
			}
			check := func(page *TopNSearch, start int) {
				t.Helper()
				got, summary, _ := collectRankedHits(t, r, r.config, page)
				if len(got) != size || size > 0 && !reflect.DeepEqual(got, want[start:start+size]) ||
					summary.Count() != stats.Count() || summary.Metric("max_score") != stats.Metric("max_score") {
					t.Fatalf("order %v start %d size %d returned %d, count %d", keys, start, size, len(got), summary.Count())
				}
			}
			check(req().SetFrom(3), 3)
			if len(keys) > 0 {
				check(req().Before(want[61].keys), 61-size)
				check(req().After(want[61].keys), 62)
			}
		}
	}
}

func BenchmarkOrdinaryIDCutoff(b *testing.B) {
	r := ordinaryReader(b, 32768)
	for j, req := range ordinaryRequests(b, r, []string{"-_score", "_id"}) {
		b.Run([]string{"ties", "after", "before", "mixed"}[j], func(b *testing.B) {
			want := scalingSearch(r, req)
			if want.count != 28086 {
				b.Fatalf("unexpected count %d", want.count)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				it, err := r.Search(context.Background(), req)
				if err != nil || scalingRead(it, 0) != want {
					b.Fatalf("unstable page: %v", err)
				}
			}
		})
	}
}
