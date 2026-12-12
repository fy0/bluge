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
	"github.com/fy0/bluge/search/collector"
	"github.com/fy0/bluge/segment"
)

// Hide optional impact and raw-norm interfaces to force ordinary traversal.
// This benchmark uses the canonical BM25 scorer without query normalization.
type referenceBM25 struct{ search.Similarity }
type referenceScorer struct{ search.Scorer }

func (s referenceBM25) Scorer(boost float64, c segment.CollectionStats, t segment.TermStats) search.Scorer {
	return referenceScorer{s.Similarity.Scorer(boost, c, t)}
}

type snapshotProbe struct {
	*bluge.TopNSearch
	segments  []int64
	collector *collector.TopNCollector
}

func (p *snapshotProbe) Collector() search.Collector {
	p.collector = p.TopNSearch.Collector().(*collector.TopNCollector)
	return p.collector
}

func (p *snapshotProbe) Searcher(r search.Reader, cfg bluge.Config) (search.Searcher, error) {
	if p.segments == nil {
		for _, s := range r.(*index.Snapshot).Segments() {
			p.segments = append(p.segments, s.(interface{ FullSize() int64 }).FullSize())
		}
	}
	return p.TopNSearch.Searcher(r, cfg)
}

type result struct {
	count    uint64
	maxScore float64
	hits     [top]*search.DocumentMatch
}

func run(r *bluge.Reader, req bluge.SearchRequest) result {
	it, err := r.Search(context.Background(), req)
	check(err)
	a := it.Aggregations()
	if !a.CountIsExact() {
		panic("inexact total")
	}
	out := result{count: a.Count(), maxScore: a.Metric("max_score")}
	for i := 0; ; i++ {
		hit, err := it.Next()
		check(err)
		if hit == nil {
			if uint64(i) != min(top, out.count) {
				panic("incorrect page length")
			}
			return out
		}
		out.hits[i] = hit
	}
}

func (res result) validate(want result, name string) {
	if res.count != want.count || res.maxScore != want.maxScore {
		panic(fmt.Sprintf("%s: got count/max %d/%g, want %d/%g", name, res.count, res.maxScore, want.count, want.maxScore))
	}
	for j := range min(top, res.count) {
		got, ref := res.hits[j], want.hits[j]
		if got.Number != ref.Number || got.Score != ref.Score || !slices.EqualFunc(got.SortValue, ref.SortValue, bytes.Equal) {
			panic(fmt.Sprintf("%s hit %d: got %d/%g/%x, want %d/%g/%x", name, j, got.Number, got.Score, got.SortValue, ref.Number, ref.Score, ref.SortValue))
		}
	}
}

// Look up stored IDs once outside the timed loop. For the same immutable
// snapshot, document number equality also implies ID equality.
func (res result) digest() string {
	type hit struct {
		ID     string
		Number uint64
		Score  float64
		Keys   [][]byte
	}
	var hits []hit
	for j := range min(top, res.count) {
		m := res.hits[j]
		var id string
		check(m.VisitStoredFields(func(field string, v []byte) bool {
			if field == "_id" {
				id = string(v)
			}
			return true
		}))
		if id == "" || len(m.SortValue) == 2 && string(m.SortValue[1]) != id {
			panic("stored ID mismatch")
		}
		hits = append(hits, hit{id, m.Number, m.Score, m.SortValue})
	}
	data, err := json.Marshal([]any{res.count, res.maxScore, hits})
	check(err)
	return fmt.Sprintf("%x", sha256.Sum256(data))
}
