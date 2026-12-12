// Command textsearch compares resident searches on the same token streams.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/blevesearch/bleve/v2"
	"github.com/blevesearch/bleve/v2/search/query"
	"github.com/fy0/bluge"
	"github.com/fy0/bluge/analysis/lang/cjk"
	"github.com/fy0/bluge/benchmarks/textsearch/zhnotes"
	"github.com/fy0/bluge/index"
	"github.com/fy0/bluge/index/mergeplan"
	"github.com/fy0/bluge/search"
	"github.com/fy0/bluge/search/collector"
	"github.com/fy0/bluge/search/similarity"
)

var (
	docs      = flag.Int("docs", 10000, "number of documents")
	batch     = flag.Int("batch", 50, "documents per batch")
	rounds    = flag.Int("rounds", 20, "measured queries per case")
	top       = flag.Int("top", 10, "hits per query")
	noMerge   = flag.Bool("no-merge", false, "disable Bluge background merge planning")
	canonical = flag.Bool("canonical", false, "use canonical BM25 in Bluge instead of Bleve-compatible BM25")
	location  = flag.String("location", "", "query an existing README Bluge index read-only instead of building synthetic indexes")
	notes     = flag.Bool("notes", false, "use the Chinese notes and 60 graded queries in zhnotes")
	parallel  = flag.Int("parallel", 1, "also measure standard aggregations with up to this many Bluge workers")
	cache     = flag.Uint64("cache-bytes", 0, "also measure a separate OpenReader with this posting cache budget")
)

func check(err error) {
	if err != nil {
		panic(err)
	}
}

type workload struct {
	name    string
	terms   []string
	minimum int
}

func fieldQueries(keys []workload, weighted bool) (bluge.Query, query.Query) {
	var bs []bluge.Query
	var vs []query.Query
	for _, field := range []string{"body", "title"} {
		boost := 1.0
		if field == "title" {
			boost = 2
		}
		var bk []bluge.Query
		var vk []query.Query
		for _, w := range keys {
			var bt []bluge.Query
			var vt []query.Query
			for _, term := range w.terms {
				bt = append(bt, bluge.NewTermQuery(term).SetField(field).SetBoost(boost))
				v := bleve.NewTermQuery(term)
				v.SetField(field)
				v.SetBoost(boost)
				vt = append(vt, v)
			}
			switch {
			case len(bt) == 1:
				bk = append(bk, bt[0])
				vk = append(vk, vt[0])
			case w.minimum == len(bt):
				bk = append(bk, bluge.NewBooleanQuery().AddMust(bt...))
				vk = append(vk, bleve.NewConjunctionQuery(vt...))
			default:
				bk = append(bk, bluge.NewBooleanQuery().AddShould(bt...).SetMinShould(w.minimum))
				v := bleve.NewDisjunctionQuery(vt...)
				v.SetMin(float64(w.minimum))
				vk = append(vk, v)
			}
		}
		if len(keys) == 1 {
			bs = append(bs, bk[0])
			vs = append(vs, vk[0])
		} else {
			bs = append(bs, bluge.NewBooleanQuery().AddMust(bk...))
			vs = append(vs, bleve.NewConjunctionQuery(vk...))
		}
		if !weighted {
			return bs[0], vs[0]
		}
	}
	return bluge.NewBooleanQuery().AddShould(bs...).SetMinShould(1), bleve.NewDisjunctionQuery(vs...)
}

// Observe the collector actually used by Reader.Search.
type request struct {
	*bluge.TopNSearch
	c        *collector.TopNCollector
	segments int
	workers  int
}

func (r *request) Collector() search.Collector {
	r.c = r.TopNSearch.Collector().(*collector.TopNCollector)
	return r.c
}

func (r *request) Searcher(i search.Reader, cfg bluge.Config) (search.Searcher, error) {
	if r.segments == 0 {
		r.segments = len(i.(*index.Snapshot).Segments())
	}
	if r.workers > 1 {
		p, ok := any(cfg).(interface{ WithSearchParallelism(int) bluge.Config })
		if !ok {
			panic("this Bluge revision cannot parallelize searches")
		}
		cfg = p.WithSearchParallelism(r.workers)
	}
	return r.TopNSearch.Searcher(i, cfg)
}

type result struct {
	ids   []string
	total uint64
}

func measure(name string, run func() result, req *request) result {
	first := run()
	times := make([]float64, *rounds)
	for i := range times {
		start := nowMS()
		got := run()
		times[i] = nowMS() - start
		if got.total != first.total || !slices.Equal(got.ids, first.ids) {
			panic("unstable result: " + name)
		}
	}
	slices.Sort(times)
	var segments int
	var scored, candidates uint64
	if req != nil {
		segments = req.segments
		scored = req.c.ScoredCandidates()
		candidates = req.c.TotalCandidates()
	}
	fmt.Printf("%s,%d,%d,%d,%d,%.4f,%.4f", name, segments, first.total, scored, candidates,
		times[(*rounds-1)/2], times[(*rounds*95-1)/100])
	if *parallel > 1 {
		partitions := 0
		if req != nil {
			if stats, ok := any(req.c).(interface{ Partitions() int }); ok {
				partitions = stats.Partitions()
			}
		}
		fmt.Printf(",%d", partitions)
	}
	fmt.Println()
	return first
}

func runBluge(reader *bluge.Reader, req *request) result {
	it, err := reader.Search(context.Background(), req)
	check(err)
	out := result{total: it.Aggregations().Count()}
	for {
		hit, err := it.Next()
		check(err)
		if hit == nil {
			break
		}
		check(hit.VisitStoredFields(func(field string, value []byte) bool {
			if field == "_id" {
				out.ids = append(out.ids, string(value))
			}
			return true
		}))
	}
	return out
}

func compare(name string, bq bluge.Query, vq query.Query, readers map[string]*bluge.Reader, bv bleve.Index) {
	for _, id := range []bool{false, true} {
		order := []string{"-_score"}
		if id {
			order = append(order, "_id")
		}
		key := fmt.Sprintf("%s,%t", name, id)
		var expected uint64
		if bv != nil {
			v := bleve.NewSearchRequestOptions(vq, *top, 0, false)
			v.SortBy(order)
			expected = measure(key+",bleve,exact", func() result {
				res, err := bv.Search(v)
				check(err)
				out := result{total: res.Total}
				for _, hit := range res.Hits {
					out.ids = append(out.ids, hit.ID)
				}
				return out
			}, nil).total
		}
		var baseline result
		for _, mode := range []string{"open", "writer", "cached"} {
			reader := readers[mode]
			if reader == nil {
				continue
			}
			req := &request{TopNSearch: bluge.NewTopNSearch(*top, bq).SortBy(order)}
			run := func() result { return runBluge(reader, req) }
			basic := measure(key+","+mode+",off", run, req)
			req.WithStandardAggregations()
			exact := measure(key+","+mode+",standard", run, req)
			if *parallel > 1 {
				req.workers = *parallel
				parallelResult := measure(fmt.Sprintf("%s,%s,standard-p%d", key, mode, *parallel), run, req)
				if parallelResult.total != exact.total || !slices.Equal(parallelResult.ids, exact.ids) {
					panic("parallel mismatch: " + mode + " " + key)
				}
			}
			if !slices.Equal(basic.ids, exact.ids) || len(exact.ids) != min(*top, int(exact.total)) ||
				(bv != nil && exact.total != expected) {
				panic(fmt.Sprintf("%s %s mismatch: Bluge %+v / %+v, Bleve total %d", key, mode, basic, exact, expected))
			}
			if mode == "open" {
				baseline = exact
			} else if baseline.total != exact.total || (id || mode == "cached") && !slices.Equal(baseline.ids, exact.ids) {
				// The writer can merge segments and change natural tie order.
				// Both OpenReaders use the same on-disk snapshot.
				panic("reader mismatch: " + mode + " " + key)
			}
		}
	}
}

func openCached(cfg bluge.Config) *bluge.Reader {
	opt, ok := any(cfg).(interface{ WithPostingCacheBytes(uint64) bluge.Config })
	if !ok {
		panic("this Bluge revision does not support -cache-bytes")
	}
	reader, err := bluge.OpenReader(opt.WithPostingCacheBytes(*cache))
	check(err)
	return reader
}

func main() {
	flag.Parse()
	if *notes && (*location != "" || *docs < 207) {
		panic("-notes requires at least 207 documents and cannot be combined with -location")
	}
	if min(*rounds, *docs, *batch, *top, *parallel) < 1 {
		panic("all numeric arguments must be positive")
	}
	header := "query,fields,id,engine,aggregations,bluge_segments,total,raw_scored,raw_postings,p50_ms,p95_ms"
	if *parallel > 1 {
		header += ",partitions"
	}
	fmt.Println(header)
	if *location != "" {
		cfg := bluge.DefaultConfig(*location)
		r, err := bluge.OpenReader(cfg)
		check(err)
		defer r.Close()
		readers := map[string]*bluge.Reader{"open": r}
		if *cache > 0 {
			readers["cached"] = openCached(cfg)
			defer readers["cached"].Close()
		}
		compare("location,body", bluge.NewMatchQuery("LOCATION").SetField("body").SetOperator(bluge.MatchQueryOperatorAnd), nil, readers, nil)
		return
	}
	dir, err := os.MkdirTemp("", "textsearch-*")
	check(err)
	defer os.RemoveAll(dir)
	cfg := bluge.DefaultConfig(filepath.Join(dir, "bluge"))
	if !*canonical {
		cfg.DefaultSimilarity = similarity.NewBleveBM25Similarity()
	}
	if *noMerge {
		// Keep -location buildable with the historical v2 reader as well.
		tunable, ok := any(cfg).(interface {
			WithMergePlanOptions(mergeplan.Options) bluge.Config
		})
		if !ok {
			panic("this Bluge revision cannot disable merge planning")
		}
		opts := mergeplan.DefaultMergePlanOptions
		opts.CalcBudget = func(int64, int64, *mergeplan.Options) int { return *docs + 1 }
		cfg = tunable.WithMergePlanOptions(opts)
	}
	path := filepath.Join(dir, "bleve")
	build(cfg, path, *docs, *batch)
	bv, err := bleve.OpenUsing(path, map[string]interface{}{"read_only": true})
	check(err)
	defer bv.Close()
	// Pin both read-only snapshots before starting the writer's merge planner.
	open, err := bluge.OpenReader(cfg)
	check(err)
	defer open.Close()
	readers := map[string]*bluge.Reader{"open": open}
	if *cache > 0 {
		readers["cached"] = openCached(cfg)
		defer readers["cached"].Close()
	}
	w, err := bluge.OpenWriter(cfg)
	check(err)
	defer w.Close()
	writer, err := w.Reader()
	check(err)
	defer writer.Close()
	readers["writer"] = writer
	if *notes {
		_, queries := zhnotes.BuildDataset()
		a := cjk.Analyzer()
		for _, q := range queries {
			var keys []workload
			for _, word := range strings.Fields(q.Text) {
				var key workload
				for _, t := range a.Analyze([]byte(word)) {
					key.terms = append(key.terms, string(t.Term))
				}
				key.minimum = (len(key.terms) + 1) / 2
				keys = append(keys, key)
			}
			bq, vq := fieldQueries(keys, true)
			compare(q.ID+",weighted", bq, vq, readers, bv)
		}
		return
	}
	mixed := []string{"人工", "智能", "wasm"}
	for _, w := range []workload{
		{"frequent", mixed[:1], 1},
		{"rare", []string{"稀有"}, 1},
		{"or", mixed, 1},
		{"and", mixed, 3},
		{"min2", mixed, 2},
	} {
		for _, weighted := range []bool{false, true} {
			bq, vq := fieldQueries([]workload{w}, weighted)
			fields := "body"
			if weighted {
				fields = "weighted"
			}
			compare(w.name+","+fields, bq, vq, readers, bv)
		}
	}
}
