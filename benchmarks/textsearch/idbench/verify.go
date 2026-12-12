// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/fy0/bluge"
	"github.com/fy0/bluge/index"
	"github.com/fy0/bluge/search"
	"github.com/fy0/bluge/search/aggregations"
	"github.com/fy0/bluge/search/collector"
	"github.com/fy0/bluge/segment"
)

// Hide optional scoring methods to force ordinary traversal on the same
// snapshot. Use the probe only during validation, outside timed searches.
type ordinary struct{ search.Similarity }
type scorer struct{ search.Scorer }

func (o ordinary) Scorer(b float64, c segment.CollectionStats, t segment.TermStats) search.Scorer {
	return scorer{o.Similarity.Scorer(b, c, t)}
}

type probe struct {
	*bluge.TopNSearch
	c        *collector.TopNCollector
	segments []int64
	cache    interface{ PostingCacheBytes() uint64 }
}

func (p *probe) Collector() search.Collector {
	p.c = p.TopNSearch.Collector().(*collector.TopNCollector)
	return p.c
}

func (p *probe) Searcher(r search.Reader, cfg bluge.Config) (search.Searcher, error) {
	if p.segments == nil {
		snapshot := r.(*index.Snapshot)
		p.cache, _ = any(snapshot).(interface{ PostingCacheBytes() uint64 })
		for _, s := range snapshot.Segments() {
			p.segments = append(p.segments, s.(interface{ FullSize() int64 }).FullSize())
		}
	}
	return p.TopNSearch.Searcher(r, cfg)
}

type page struct {
	total uint64
	max   float64
	hits  [top]*search.DocumentMatch
}

func reference(r *bluge.Reader, q *bluge.TopNSearch) page {
	// A per-document aggregation forces the ordinary collector to load
	// every hit's requested fields even after its heap fills.
	req := bluge.NewTopNSearch(q.Size(), q.Query()).SetFrom(q.From()).SortByCustom(q.SortOrder()).WithStandardAggregations()
	req.AddAggregation("types", aggregations.NewTermsAggregation(search.Field("type"), 1))
	return run(r, req)
}

func run(r *bluge.Reader, q bluge.SearchRequest) page {
	it, err := r.Search(context.Background(), q)
	check(err)
	stats := it.Aggregations()
	if !stats.CountIsExact() {
		panic("partial count")
	}
	out := page{total: stats.Count(), max: stats.Metric("max_score")}
	for i := 0; ; i++ {
		hit, err := it.Next()
		check(err)
		if hit == nil {
			return out
		}
		out.hits[i] = hit
	}
}

func (p page) verify(q workload, ref page) {
	if p.total != ref.total || p.max != ref.max {
		panic(q.name + ": count or max score mismatch")
	}
	size := min(top, max(0, int(ref.total)-q.req.From()))
	for i, hit := range p.hits {
		want := ref.hits[i]
		if i >= size {
			if want != nil || hit != nil {
				panic(q.name + ": wrong page length")
			}
			continue
		}
		if want == nil || hit == nil || hit.Number != want.Number || hit.Score != want.Score ||
			!slices.EqualFunc(hit.SortValue, want.SortValue, bytes.Equal) ||
			!slices.EqualFunc(hit.DocValues("_id"), want.DocValues("_id"), bytes.Equal) {
			panic(fmt.Sprintf("%s: hit %d differs from ordinary traversal", q.name, i))
		}
	}
}

// The snapshot fingerprint and document number identify a unique stored ID.
// Include stored values only in a digest and read them outside timed loops.
func (p page) digest() string {
	h := sha256.New()
	enc := json.NewEncoder(h)
	check(enc.Encode([]any{p.total, p.max}))
	for _, hit := range p.hits {
		if hit == nil {
			break
		}
		var id string
		check(hit.VisitStoredFields(func(k string, v []byte) bool {
			if k == "_id" {
				id = string(v)
			}
			return true
		}))
		dv := hit.DocValues("_id")
		if id == "" || len(hit.SortValue) == 2 && (len(dv) != 1 || string(dv[0]) != id || string(hit.SortValue[1]) != id) {
			panic("ID key, DocValues and stored ID disagree")
		}
		check(enc.Encode([]any{id, hit.Number, hit.Score, hit.SortValue, dv}))
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}
