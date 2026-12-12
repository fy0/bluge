// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package collector

import (
	"context"
	"math"
	"testing"

	"github.com/fy0/bluge/search"
	"github.com/fy0/bluge/search/aggregations"
)

func TestScoreCutoffUsesRetainedWindow(t *testing.T) {
	for _, size := range []int{3, 13} {
		s := &countingMatches{}
		s.matches = makeMatches(100, 1)
		s.matches[0].Score = 10
		for _, m := range s.matches[1 : 1+size] {
			m.Score = 5
		}
		order := search.ParseSortOrderStrings([]string{"-_score", "_id"})
		cursor := &search.DocumentMatch{Score: 8}
		order.Compute(cursor)
		c := NewTopNCollectorAfter(size, order, cursor.SortValue, false)
		aggs := search.Aggregations{"count": aggregations.CountMatches(), "max_score": aggregations.Max(search.DocumentScore())}
		it, err := c.Collect(context.Background(), aggs, s)
		if err != nil {
			t.Fatal(err)
		}
		if s.visits != size || it.Aggregations().Count() != 100 || it.Aggregations().Metric("max_score") != 10 {
			t.Fatalf("size %d visits %d, count %d, max score %g", size, s.visits, it.Aggregations().Count(), it.Aggregations().Metric("max_score"))
		}
		for n := size + 1; n > 1; n-- {
			m, err := it.Next()
			if err != nil || m == nil || int(m.Number) != n {
				t.Fatalf("want %d got %v, %v", n, m, err)
			}
		}
	}
}

func TestScoreCutoffEncodedOrder(t *testing.T) {
	scores := []float64{math.Copysign(math.NaN(), -1), math.Inf(-1), -1, math.Copysign(0, -1), 0, 1, math.Inf(1), math.NaN()}
	for _, reverse := range []bool{true, false} {
		order := search.ParseSortOrderStrings([]string{"-_score", "title"})
		if reverse {
			order.Reverse()
		}
		noCursor := NewTopNCollectorAfter(1, order, [][]byte{{0xff}, nil}, reverse).scoreCutoff(nil)
		if noCursor.cursor != nil {
			t.Fatal("invalid cursor was treated as a score")
		}
		for _, threshold := range scores {
			bound := &search.DocumentMatch{Score: threshold}
			order.Compute(bound)
			cursor := NewTopNCollectorAfter(1, order, bound.SortValue, reverse).scoreCutoff(nil)
			for _, score := range scores {
				doc := &search.DocumentMatch{Score: score}
				order.Compute(doc)
				cmp := order.Compare(doc, bound)
				before, err := cursor.reject(doc, nil)
				if err != nil || before != (cmp < 0) {
					t.Fatalf("cursor %g score %g reverse %t before %t cmp %d, %v", threshold, score, reverse, before, cmp, err)
				}
				below, err := noCursor.reject(doc, bound)
				if err != nil || below != (cmp > 0) {
					t.Fatalf("worst %g score %g reverse %t below %t cmp %d, %v", threshold, score, reverse, below, cmp, err)
				}
			}
		}
	}
}
