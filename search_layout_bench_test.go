// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package bluge

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fy0/bluge/analysis"
	"github.com/fy0/bluge/analysis/tokenizer"
	"github.com/fy0/bluge/index/mergeplan"
	"github.com/fy0/bluge/search"
	"github.com/fy0/bluge/search/collector"
	"github.com/fy0/bluge/search/searcher"
	"github.com/fy0/bluge/segment"
)

const layoutBatch = 12288

type layoutDoc struct{ id, body string }

func layoutCorpus() []layoutDoc {
	docs := make([]layoutDoc, 4*layoutBatch)
	r := rand.New(rand.NewPCG(0x5516a913, 0x238c16b2))
	for i := range docs {
		body := strings.Repeat("pad ", 1+r.IntN(31))
		if r.IntN(10) < 7 {
			body += strings.Repeat("alpha ", 1+r.IntN(6))
		}
		if r.IntN(10) < 4 {
			body += strings.Repeat("beta ", 1+r.IntN(5))
		}
		docs[i] = layoutDoc{fmt.Sprintf("note/%012d", i), body}
	}
	r.Shuffle(len(docs), func(i, j int) { docs[i], docs[j] = docs[j], docs[i] })
	return docs
}

// The cost of sorting the incoming stream is included in the build time.
// Report it separately too. The benchmark never changes the writer policy.
func layoutIndex(b *testing.B, name string, docs []layoutDoc) (*Reader, time.Duration, time.Duration, int64) {
	dir := b.TempDir()
	opts := mergeplan.DefaultMergePlanOptions
	opts.CalcBudget = func(int64, int64, *mergeplan.Options) int { return 100 }
	cfg := DefaultConfig(dir).WithMergePlanOptions(opts)
	cfg.indexConfig.MinSegmentsForInMemoryMerge = 100
	cmp := func(a, b layoutDoc) int { return strings.Compare(a.id, b.id) }
	start := time.Now()
	switch name {
	case "asc", "desc":
		slices.SortFunc(docs, cmp)
		if name == "desc" {
			slices.Reverse(docs)
		}
	case "batch":
		for part := range slices.Chunk(docs, layoutBatch) {
			slices.SortFunc(part, cmp)
		}
	}
	prep := time.Since(start)
	w, err := OpenWriter(cfg)
	if err != nil {
		b.Fatal(err)
	}
	a := &analysis.Analyzer{Tokenizer: tokenizer.NewWhitespaceTokenizer()}
	for part := range slices.Chunk(docs, layoutBatch) {
		batch := NewBatch()
		for _, d := range part {
			batch.Insert(NewDocument(d.id).AddField(NewTextField("body", d.body).WithAnalyzer(a)).
				AddField(NewKeywordField("tag", "same")))
		}
		if err := w.Batch(batch); err != nil {
			b.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		b.Fatal(err)
	}
	elapsed := time.Since(start)
	files, err := os.ReadDir(dir)
	if err != nil {
		b.Fatal(err)
	}
	var size int64
	for _, f := range files {
		if ext := filepath.Ext(f.Name()); ext == ".seg" || ext == ".snp" {
			info, err := f.Info()
			if err != nil {
				b.Fatal(err)
			}
			size += info.Size()
		}
	}
	r, err := OpenReader(cfg)
	if err != nil {
		b.Fatal(err)
	}
	if size == 0 || len(r.reader.Segments()) != 4 {
		b.Fatal("unexpected index layout")
	}
	return r, elapsed, prep, size
}

type layoutHit struct {
	score        float64
	scoreKey, id string
}

type layoutPage struct {
	hits     [10]layoutHit
	total    uint64
	maxScore float64
}

// On a known sorted stream, score ties already arrive in ID order. Include
// the cost of loading IDs for the final page and emitting both sort keys.
func layoutCollect(req *TopNSearch, s search.Searcher, restore search.SortOrder) (layoutPage, uint64) {
	c := req.Collector().(*collector.TopNCollector)
	it, err := c.Collect(context.Background(), req.Aggregations(), s)
	if err != nil {
		panic(err)
	}
	if !it.Aggregations().CountIsExact() {
		panic("unexpected partial count")
	}
	p := layoutPage{total: it.Aggregations().Count(), maxScore: it.Aggregations().Metric("max_score")}
	var sc *search.Context
	var fields []string
	if restore != nil {
		sc = search.NewSearchContext(0, 2)
		fields = restore.Fields()
	}
	for j := 0; ; j++ {
		m, err := it.Next()
		if err != nil {
			panic(err)
		}
		if m == nil {
			if j != len(p.hits) {
				panic("expected full page")
			}
			return p, c.ScoredCandidates()
		}
		if restore != nil {
			if err := m.LoadDocumentValues(sc, fields); err != nil {
				panic(err)
			}
			restore.Compute(m)
		}
		p.hits[j] = layoutHit{m.Score, string(m.SortValue[0]), string(m.SortValue[1])}
	}
}

// Batch order does not imply global order. Collect each ascending segment
// separately with global BM25 statistics, then merge by score and ID.
func layoutLocal(r *Reader, term, field string, req *TopNSearch, order search.SortOrder) (layoutPage, uint64) {
	stats, err := r.reader.CollectionStats(field)
	if err != nil {
		panic(err)
	}
	var df, scored uint64
	var readers []localTermReader
	for _, item := range r.reader.Segments() {
		seg := item.(interface{ Segment() segment.Segment }).Segment()
		d, err := seg.Dictionary(field)
		if err != nil {
			panic(err)
		}
		defer d.Close()
		pl, err := d.PostingsList([]byte(term), item.Deleted(), nil)
		if err != nil {
			panic(err)
		}
		df += pl.Count()
		readers = append(readers, localTermReader{Reader: r.reader, seg: seg, list: pl})
	}
	scorer := r.config.DefaultSimilarity.Scorer(1, stats, globalFrequency(df))
	var page layoutPage
	all := make([]layoutHit, 0, len(readers)*len(page.hits))
	for i := range readers {
		s, err := searcher.NewTermSearcher(&readers[i], term, field, 1, scorer, search.SearcherOptions{})
		if err != nil {
			panic(err)
		}
		p, n := layoutCollect(req, s, order)
		scored += n
		page.total += p.total
		page.maxScore = max(page.maxScore, p.maxScore)
		all = append(all, p.hits[:]...)
	}
	slices.SortFunc(all, func(a, b layoutHit) int {
		if a.score > b.score {
			return -1
		}
		if a.score < b.score {
			return 1
		}
		return strings.Compare(a.id, b.id)
	})
	copy(page.hits[:], all)
	return page, scored
}

func layoutSearch(r *Reader, cfg Config, req *TopNSearch, restore search.SortOrder) (layoutPage, uint64) {
	s, err := req.Searcher(r.reader, cfg)
	if err != nil {
		panic(err)
	}
	return layoutCollect(req, s, restore)
}

// Set BLUGE_LAYOUT_ROTATION to 0,1,2,3 in separate processes to rotate
// build order. Build and size measurements repeat across rows of a layout.
func BenchmarkIDLayout(b *testing.B) {
	docs := layoutCorpus()
	names := []string{"random", "asc", "desc", "batch"}
	start, _ := strconv.Atoi(os.Getenv("BLUGE_LAYOUT_ROTATION"))
	verified := make(map[string]layoutPage)
	for i := range names {
		name := names[(i+start)%len(names)]
		r, build, prep, size := layoutIndex(b, name, slices.Clone(docs))
		ref := r.config
		ref.DefaultSimilarity = noImpactSimilarity{r.config.DefaultSimilarity}
		for _, q := range []struct {
			name, term, field string
			query             Query
		}{
			{"equal", "same", "tag", NewTermQuery("same").SetField("tag")},
			{"varied", "alpha", "body", NewTermQuery("alpha").SetField("body")},
			{"or", "", "body", NewMatchQuery("alpha beta").SetField("body")},
		} {
			for _, dir := range []string{"asc", "desc"} {
				key := "_id"
				if dir == "desc" {
					key = "-_id"
				}
				req := NewTopNSearch(10, q.query).SortBy([]string{"-_score", key}).WithStandardAggregations()
				score := NewTopNSearch(10, q.query).WithStandardAggregations()
				want, _ := layoutSearch(r, ref, req, nil)
				label := q.name + "/" + dir
				if prev, ok := verified[label]; ok && prev != want {
					b.Fatalf("%s/%s changed reference page", name, label)
				}
				verified[label] = want
				measure := func(mode string, run func() (layoutPage, uint64)) {
					b.Run(name+"/"+label+"/"+mode, func(b *testing.B) {
						got, n := run()
						if got != want {
							b.Fatalf("got %+v want %+v", got, want)
						}
						b.ReportAllocs()
						b.ResetTimer()
						for range b.N {
							if got, _ := run(); got != want {
								b.Fatal("unstable layout")
							}
						}
						b.StopTimer()
						b.ReportMetric(float64(build.Nanoseconds()), "build-ns")
						b.ReportMetric(float64(prep.Nanoseconds()), "sort-ns")
						b.ReportMetric(float64(size), "index-B")
						b.ReportMetric(float64(want.total), "hits")
						b.ReportMetric(float64(n), "scored")
					})
				}
				measure("explicit", func() (layoutPage, uint64) { return layoutSearch(r, r.config, req, nil) })
				if name == dir {
					measure("natural", func() (layoutPage, uint64) { return layoutSearch(r, r.config, score, req.SortOrder()) })
				}
				if name == "batch" && dir == "asc" && q.term != "" {
					measure("local", func() (layoutPage, uint64) { return layoutLocal(r, q.term, q.field, score, req.SortOrder()) })
				}
			}
		}
		if err := r.Close(); err != nil {
			b.Fatal(err)
		}
	}
}
