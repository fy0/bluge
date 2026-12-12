package bluge

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/fy0/bluge/index/mergeplan"
	"github.com/fy0/bluge/search"
	"github.com/fy0/bluge/search/collector"
	"github.com/fy0/bluge/search/similarity"
)

type rankedHit struct {
	number uint64
	score  float64
	keys   [][]byte
}

func TestRawTopNBooleanMatchesFullTraversal(t *testing.T) {
	cfg := InMemoryOnlyConfig()
	cfg.indexConfig.MinSegmentsForInMemoryMerge = 1000
	cfg.indexConfig.MergePlanOptions.CalcBudget = func(int64, int64, *mergeplan.Options) int { return 1000 }
	w, err := OpenWriter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	id := func(n int) string { return fmt.Sprintf("doc-%05d", 4096-n) }
	for start := 0; start < 4096; start += 1024 {
		batch := NewBatch()
		for i := start; i < start+1024; i++ {
			body, title := "alpha", "beta"
			if i%2 == 0 {
				body += " beta"
			}
			if i%3 == 0 {
				body += " gamma"
			}
			if i == 2 || i == 63 || i == 64 || i == 4094 || i%257 == 0 {
				body += " rare"
			}
			if i%4 == 0 {
				title += " alpha"
			}
			if i%5 == 0 {
				title += " gamma"
			}
			if i%1024 >= 64 {
				body += strings.Repeat(" other", 12)
				title += strings.Repeat(" x", 7)
			}
			batch.Insert(NewDocument(id(i)).AddField(NewTextField("body", body)).AddField(NewTextField("title", title)))
		}
		if err := w.Batch(batch); err != nil {
			t.Fatal(err)
		}
	}
	deletions := NewBatch()
	for _, n := range []int{0, 1, 1024, 3151, 4095} {
		deletions.Delete(Identifier(id(n)))
	}
	if err := w.Batch(deletions); err != nil {
		t.Fatal(err)
	}
	r, err := w.Reader()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	field := func(name string, boost float64) Query {
		group := NewMatchQuery("alpha beta gamma").SetField(name).SetMinShould(2).SetBoost(boost)
		return NewBooleanQuery().AddMust(group)
	}
	queries := []struct {
		name string
		q    Query
		raw  bool
	}{
		{"flat", NewMatchQuery("alpha beta").SetField("body").SetBoost(1.7), true},
		{"min2", NewMatchQuery("alpha beta gamma").SetField("body").SetMinShould(2), true},
		{"nested", NewBooleanQuery().AddShould(field("title", 2), field("body", 1)).SetMinShould(1), true},
		{"both", NewBooleanQuery().AddShould(field("title", 2), field("body", 1)).SetMinShould(2), true},
		{"missing", NewMatchQuery("alpha beta nope").SetField("body").SetMinShould(2), true},
		{"mixed", NewMatchQuery("alpha rare").SetField("body"), true},
		{"mixed-min2", NewMatchQuery("alpha rare").SetField("body").SetMinShould(2), true},
		{"mixed-nested", NewBooleanQuery().AddShould(field("title", 2), NewTermQuery("rare").SetField("body")), true},
		{"mixed-and", NewMatchQuery("alpha rare").SetField("body").SetOperator(MatchQueryOperatorAnd), false},
		{"excluded", NewBooleanQuery().AddShould(field("body", 1)).AddMustNot(NewTermQuery("gamma").SetField("body")), false},
		{"and", NewMatchQuery("alpha beta").SetField("body").SetOperator(MatchQueryOperatorAnd), true},
	}
	for _, tc := range queries {
		t.Run(tc.name, func(t *testing.T) {
			for _, sim := range []search.Similarity{similarity.NewBM25Similarity(), similarity.NewBleveBM25Similarity()} {
				cfg.DefaultSimilarity = sim
				baseline := cfg
				baseline.DefaultSimilarity = noImpactSimilarity{sim}
				for _, order := range [][]string{{"-_score"}, {"-_score", "_id"}, {"-_score", "-_id"}} {
					for _, standard := range []bool{true, false} {
						req := NewTopNSearch(10, tc.q).SetFrom(4).SortBy(order)
						if standard {
							req.WithStandardAggregations()
						}
						want, full, slow := collectRankedHits(t, r, baseline, req)
						got, stats, c := collectRankedHits(t, r, cfg, req)
						if slow.TotalCandidates() != 0 || (c.TotalCandidates() > 0) != tc.raw {
							t.Fatalf("order %v, standard %v: candidates %d, baseline %d", order, standard, c.TotalCandidates(), slow.TotalCandidates())
						}
						if !reflect.DeepEqual(got, want) || stats.Count() != full.Count() || stats.Metric("max_score") != full.Metric("max_score") {
							t.Fatalf("order %v, standard %v: got count=%d %v, want count=%d %v", order, standard, stats.Count(), got, full.Count(), want)
						}
						if tc.name == "flat" && standard && (stats.Count() != 4091 || c.ScoredCandidates() >= stats.Count()) {
							t.Fatalf("expected fewer scored candidates than distinct matches, got %d / %d", c.ScoredCandidates(), stats.Count())
						}
					}
				}
			}
		})
	}
}

func collectRankedHits(t *testing.T, reader *Reader, config Config, req *TopNSearch) ([]rankedHit, *search.Bucket, *collector.TopNCollector) {
	t.Helper()
	s, err := req.Searcher(reader.reader, config)
	if err != nil {
		t.Fatal(err)
	}
	c := req.Collector().(*collector.TopNCollector)
	it, err := c.Collect(context.Background(), req.Aggregations(), s)
	if err != nil {
		t.Fatal(err)
	}
	var hits []rankedHit
	for {
		m, err := it.Next()
		if err != nil {
			t.Fatal(err)
		}
		if m == nil {
			break
		}
		hits = append(hits, rankedHit{m.Number, m.Score, m.SortValue})
	}
	return hits, it.Aggregations(), c
}

func TestRawTopNIDTiesAndSkipping(t *testing.T) {
	cfg := InMemoryOnlyConfig()
	w, err := OpenWriter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	batch := NewBatch()
	// The last block ties the first and has better IDs. Interior blocks lose
	// on score alone. Include enough documents to cross a DocValues chunk.
	for i := 0; i < 2048; i++ {
		text := "alpha beta"
		if i >= 64 && i < 1984 {
			text += strings.Repeat(" other", 20)
		}
		id := fmt.Sprintf("id-%04d", 2048-i)
		batch.Insert(NewDocument(id).AddField(NewTextField("body", text)))
	}
	if err := w.Batch(batch); err != nil {
		t.Fatal(err)
	}
	r, err := w.Reader()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for _, sim := range []search.Similarity{similarity.NewBM25Similarity(), similarity.NewBleveBM25Similarity()} {
		cfg.DefaultSimilarity = sim
		baseline := cfg
		baseline.DefaultSimilarity = noImpactSimilarity{sim}
		for _, key := range []string{"_id", "-_id"} {
			for _, standard := range []bool{true, false} {
				q := NewTermQuery("alpha").SetField("body")
				req := NewTopNSearch(10, q).SetFrom(3).SortBy([]string{"-_score", key})
				if standard {
					req.WithStandardAggregations()
				}
				want, full, _ := collectRankedHits(t, r, baseline, req)
				got, bucket, c := collectRankedHits(t, r, cfg, req)
				if !reflect.DeepEqual(got, want) || bucket.Count() != full.Count() || bucket.Metric("max_score") != full.Metric("max_score") {
					t.Fatalf("%s standard=%t: got %+v, want %+v", key, standard, got, want)
				}
				scored, skipped := uint64(128), uint64(0)
				if key == "-_id" {
					// The final block can tie on score but all its IDs are smaller.
					scored, skipped = 64, 1
				}
				if c.TotalCandidates() != 2048 || c.ScoredCandidates() != scored || c.IDBlocksSkipped() != skipped {
					t.Fatalf("score and %s: scored %d of %d, ID skips %d", key, c.ScoredCandidates(), c.TotalCandidates(), c.IDBlocksSkipped())
				}
				if key == "_id" && string(got[0].keys[1]) != "id-0004" {
					t.Fatalf("lost a later tie: %+v", got)
				}
				page := NewTopNSearch(5, q).SortBy([]string{"-_score", key}).After(got[4].keys)
				next, _, pc := collectRankedHits(t, r, cfg, page)
				if pc.TotalCandidates() != 0 || !reflect.DeepEqual(next, got[5:]) {
					t.Fatalf("bad next page: %+v", next)
				}
			}
		}
	}
}

func TestRawTopNShortLists(t *testing.T) {
	cfg := DefaultConfig(t.TempDir())
	w, err := OpenWriter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for part := range 3 {
		b := NewBatch()
		for j := range 21 {
			id := fmt.Sprintf("%03d", 100-part*21-j)
			body := "rare"
			if j%3 == 0 {
				body += " other"
			}
			b.Insert(NewDocument(id).AddField(NewTextField("body", body)))
		}
		if err := w.Batch(b); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Delete(Identifier("097")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := OpenReader(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	for _, sim := range []search.Similarity{similarity.NewBM25Similarity(), similarity.NewBleveBM25Similarity()} {
		cfg.DefaultSimilarity = sim
		baseline := cfg
		baseline.DefaultSimilarity = noImpactSimilarity{sim}
		for _, order := range [][]string{{"-_score"}, {"-_score", "_id"}, {"-_score", "-_id"}} {
			for _, from := range []int{0, 4, 61, 62} {
				req := NewTopNSearch(10, NewTermQuery("rare").SetField("body")).SetFrom(from).SortBy(order).WithStandardAggregations()
				want, full, _ := collectRankedHits(t, r, baseline, req)
				got, stats, c := collectRankedHits(t, r, cfg, req)
				if c.TotalCandidates() != 62 || c.ScoredCandidates() != 62 || stats.Count() != 62 || !stats.CountIsExact() || !reflect.DeepEqual(got, want) || stats.Metric("max_score") != full.Metric("max_score") {
					t.Fatalf("order %v from %d, count %d, got %v, want %v", order, from, stats.Count(), got, want)
				}
			}
		}
	}
}
