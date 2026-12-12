// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package bluge

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/fy0/bluge/analysis"
	"github.com/fy0/bluge/analysis/tokenizer"
	"github.com/fy0/bluge/index/mergeplan"
	"github.com/fy0/bluge/search"
	"github.com/fy0/bluge/search/searcher"
	"github.com/fy0/bluge/segment"
)

func scalingReaders(b *testing.B) (*Reader, *Reader) {
	opts := mergeplan.DefaultMergePlanOptions
	opts.CalcBudget = func(int64, int64, *mergeplan.Options) int { return 100 }
	cfg := DefaultConfig(b.TempDir()).WithMergePlanOptions(opts)
	cfg.indexConfig.MinSegmentsForInMemoryMerge = 100
	w, err := OpenWriter(cfg)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := w.Close(); err != nil {
			b.Error(err)
		}
	})
	a := &analysis.Analyzer{Tokenizer: tokenizer.NewWhitespaceTokenizer()}
	for start := 0; start < 100000; start += 12500 {
		batch := NewBatch()
		for i := start; i < start+12500; i++ {
			s := strings.Repeat("doc ", 1+i%13)
			if i%2 == 0 {
				s += strings.Repeat("common ", 1+i%7)
			}
			if i%997 == 0 {
				s += "rare "
			}
			batch.Insert(NewDocument(fmt.Sprintf("%09d", 100000-i)).AddField(NewTextField("body", s).WithAnalyzer(a)))
		}
		if err := w.Batch(batch); err != nil {
			b.Fatal(err)
		}
	}
	wr, err := w.Reader()
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = wr.Close() })
	r, err := OpenReader(cfg)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = r.Close() })
	for _, reader := range []*Reader{wr, r} {
		if n := len(reader.reader.Segments()); n != 8 {
			b.Fatalf("expected 8 segments, got %d", n)
		}
	}
	return r, wr
}

type scalingHit struct {
	number uint64
	score  float64
	id     string
}
type scalingResult struct {
	count    uint64
	maxScore float64
	hits     [10]scalingHit
}

func scalingSearch(r *Reader, req *TopNSearch) scalingResult {
	it, err := r.Search(context.Background(), req)
	if err != nil {
		panic(err)
	}
	return scalingRead(it, 0)
}

func scalingRead(it search.DocumentMatchIterator, base uint64) scalingResult {
	if !it.Aggregations().CountIsExact() {
		panic("partial count")
	}
	out := scalingResult{count: it.Aggregations().Count(), maxScore: it.Aggregations().Metric("max_score")}
	for j := 0; ; j++ {
		m, err := it.Next()
		if err != nil {
			panic(err)
		}
		if m == nil {
			return out
		}
		out.hits[j] = scalingHit{base + m.Number, m.Score, string(m.SortValue[1])}
	}
}

// Each worker runs independent queries on the same snapshot. ns/op is
// reciprocal aggregate throughput, not the latency of an individual query.
func BenchmarkSearchConcurrency(b *testing.B) {
	open, writer := scalingReaders(b)
	for _, term := range []string{"absent", "rare", "common"} {
		req := NewTopNSearch(10, NewTermQuery(term).SetField("body")).SortBy([]string{"-_score", "_id"}).WithStandardAggregations()
		want := scalingSearch(open, req)
		if want.count != map[string]uint64{"absent": 0, "rare": 101, "common": 50000}[term] {
			b.Fatal(want)
		}
		for name, r := range map[string]*Reader{"open": open, "writer": writer} {
			for _, n := range []int{1, 8, 32} {
				b.Run(fmt.Sprintf("%s/%s/%d", term, name, n), func(b *testing.B) {
					if scalingSearch(r, req) != want {
						b.Fatal("reader mismatch")
					}
					b.ReportAllocs()
					b.ResetTimer()
					var wg sync.WaitGroup
					for i := range n {
						wg.Add(1)
						go func() {
							defer wg.Done()
							for j := i; j < b.N; j += n {
								if scalingSearch(r, req) != want {
									b.Error("unstable search")
									return
								}
							}
						}()
					}
					wg.Wait()
				})
			}
		}
	}
}

// Experimental single-term implementation. Document numbers and DocValues
// are local to a segment, but BM25 must use the global df and field stats.
type localTermReader struct {
	search.Reader
	seg  segment.Segment
	list segment.PostingsList
	base uint64
}

func (r *localTermReader) PostingsIterator(_ []byte, _ string, f, n, v bool) (segment.PostingsIterator, error) {
	return r.list.Iterator(f, n, v, nil)
}

func (r *localTermReader) DocumentValueReader(fields []string) (segment.DocumentValueReader, error) {
	return r.seg.DocumentValueReader(fields)
}

type globalFrequency uint64

func (f globalFrequency) DocumentFrequency() uint64 { return uint64(f) }

func scalingSplit(r *Reader, req *TopNSearch, term string, workers int) scalingResult {
	stats, err := r.reader.CollectionStats("body")
	if err != nil {
		panic(err)
	}
	segments := r.reader.Segments()
	readers := make([]localTermReader, len(segments))
	var base, df uint64
	for j, s := range segments {
		seg := s.(interface{ Segment() segment.Segment }).Segment()
		d, err := seg.Dictionary("body")
		if err != nil {
			panic(err)
		}
		pl, err := d.PostingsList([]byte(term), s.Deleted(), nil)
		if err != nil {
			panic(err)
		}
		defer d.Close()
		readers[j] = localTermReader{r.reader, seg, pl, base}
		df += pl.Count()
		base += seg.Count()
	}
	scorer := r.config.DefaultSimilarity.Scorer(1, stats, globalFrequency(df))
	results := make([]scalingResult, len(readers))
	run := func(i int) {
		for j := i; j < len(readers); j += workers {
			s, err := searcher.NewTermSearcher(&readers[j], term, "body", 1, scorer, search.SearcherOptions{})
			if err != nil {
				panic(err)
			}
			it, err := req.Collector().Collect(context.Background(), req.Aggregations(), s)
			if err != nil {
				panic(err)
			}
			results[j] = scalingRead(it, readers[j].base)
		}
	}
	var wg sync.WaitGroup
	for i := 1; i < workers; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); run(i) }()
	}
	run(0)
	wg.Wait()
	var out scalingResult
	hits := make([]scalingHit, 0, 10*len(results))
	for _, result := range results {
		out.count += result.count
		out.maxScore = max(out.maxScore, result.maxScore)
		hits = append(hits, result.hits[:min(10, result.count)]...)
	}
	slices.SortFunc(hits, func(a, b scalingHit) int {
		if a.score > b.score {
			return -1
		}
		if a.score < b.score {
			return 1
		}
		return strings.Compare(a.id, b.id)
	})
	copy(out.hits[:], hits)
	return out
}

func BenchmarkSearchSplit(b *testing.B) {
	r, _ := scalingReaders(b)
	for _, term := range []string{"rare", "common"} {
		req := NewTopNSearch(10, NewTermQuery(term).SetField("body")).SortBy([]string{"-_score", "_id"}).WithStandardAggregations()
		want := scalingSearch(r, req)
		for _, n := range []int{0, 1, 2, 4, 8} {
			b.Run(fmt.Sprintf("%s/%d", term, n), func(b *testing.B) {
				run := func() scalingResult {
					if n == 0 {
						return scalingSearch(r, req)
					}
					return scalingSplit(r, req, term, n)
				}
				if got := run(); got != want {
					b.Fatalf("got %+v, want %+v", got, want)
				}
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					if run() != want {
						b.Fatal("unstable split")
					}
				}
			})
		}
	}
}

// BenchmarkMixedPostings combines one short list (101 hits across eight
// segments) with a long one (50,000 hits). Also works on the serial baseline.
func BenchmarkMixedPostings(b *testing.B) {
	r, _ := scalingReaders(b)
	cfg := r.config
	for _, minimum := range []int{1, 2} {
		q := NewMatchQuery("common rare").SetField("body").SetMinShould(minimum)
		req := NewTopNSearch(10, q).SortBy([]string{"-_score", "_id"}).WithStandardAggregations()
		r.config.DefaultSimilarity = noImpactSimilarity{cfg.DefaultSimilarity}
		want := scalingSearch(r, req)
		r.config = cfg
		b.Run(fmt.Sprintf("min%d", minimum), func(b *testing.B) {
			if got := scalingSearch(r, req); got != want {
				b.Fatalf("got %+v, want %+v", got, want)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if scalingSearch(r, req) != want {
					b.Fatal("mixed postings mismatch")
				}
			}
		})
	}
}
