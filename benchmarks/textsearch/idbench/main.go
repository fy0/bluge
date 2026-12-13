// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

// Command idbench validates score ties and ordinary mixed queries on frozen
// snapshots. Measure one layout per process to isolate order effects.
package main

import (
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"

	"github.com/fy0/bluge"
)

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func main() {
	root := flag.String("index", "", "index root")
	buildAll := flag.Bool("build", false, "create indexes and exit")
	n := flag.Int("docs", 48000, "number of documents to index before deletions")
	layout := flag.String("layout", "", "measure ordered, permuted or prefix (short, long or churn with -mix)")
	rounds := flag.Int("rounds", 20, "timed repetitions per case")
	workers := flag.Int("workers", 8, "also measure this many concurrent requests (1 to disable)")
	parallel := flag.Int("parallel", 1, "maximum workers within each request")
	cache := flag.Uint64("cache-bytes", 0, "posting cache budget in bytes for the measured reader")
	dense := flag.Bool("dense", false, "measure the dense Boolean query suite on the same indexes")
	mix := flag.Bool("mix", false, "build or measure the independent mixed-frequency indexes")
	text := flag.String("text", "", "build or measure notes, scale or articles, or measure articles as lexical")
	shuffle := flag.Bool("shuffle", false, "build a second mix corpus with new seeds and shuffled deletion targets")
	flag.Parse()
	names := []string{"ordered", "permuted", "prefix"}
	if *mix {
		names = []string{"short", "long", "churn"}
	}
	if *text != "" {
		if (textLayouts[*text] == nil && (*text != lexicalLayout || *buildAll)) || *dense || *mix || *layout != "" {
			flag.Usage()
			os.Exit(2)
		}
		names = []string{*text}
		if !*buildAll {
			*layout = *text
		}
	}
	if *root == "" || *n < 1000 || min(*rounds, *parallel, *workers) < 1 || *dense && *mix ||
		*shuffle && (!*buildAll || !*mix) || *buildAll && *layout != "" || !*buildAll && !slices.Contains(names, *layout) {
		flag.Usage()
		os.Exit(2)
	}
	if *buildAll {
		check(os.Mkdir(*root, 0700))
		for _, name := range names {
			build(filepath.Join(*root, name), name, *n, *shuffle)
		}
		return
	}
	dir := *layout
	if dir == lexicalLayout {
		dir = articlesLayout
	}
	benchmark(filepath.Join(*root, dir), *layout, *rounds, *workers, *parallel, *dense, *cache)
}

func fingerprint(path string) string {
	files, err := os.ReadDir(path)
	check(err)
	h := sha256.New()
	for _, item := range files {
		if ext := filepath.Ext(item.Name()); ext == ".seg" || ext == ".snp" {
			f, err := os.Open(filepath.Join(path, item.Name()))
			check(err)
			b := sha256.New()
			_, err = io.Copy(b, f)
			check(err)
			check(f.Close())
			fmt.Fprintf(h, "%s %x\n", item.Name(), b.Sum(nil))
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

type counters interface {
	IDComparisons() uint64
	IDBlocksSkipped() uint64
	IDValuesLoaded() uint64
}

type sample struct {
	Name       string  `json:"name"`
	Total      uint64  `json:"total"`
	Digest     string  `json:"digest"`
	Scored     uint64  `json:"raw_scored"`
	Postings   uint64  `json:"raw_postings"`
	Partitions int     `json:"partitions"`
	Compared   *uint64 `json:"id_comparisons"`
	Skipped    *uint64 `json:"id_blocks_skipped"`
	Loaded     *uint64 `json:"id_values_loaded"`
	P50        int64   `json:"p50_ns"`
	P95        int64   `json:"p95_ns"`
	Times      []int64 `json:"times_ns"`
}

type report struct {
	Layout   string   `json:"layout"`
	Index    string   `json:"index_sha256"`
	Segments []int64  `json:"segment_lengths"`
	Live     uint64   `json:"live"`
	Go       string   `json:"go"`
	Procs    int      `json:"gomaxprocs"`
	Parallel int      `json:"parallel"`
	Workers  int      `json:"workers"`
	First    int64    `json:"first_tie_asc_ns,omitempty"`
	Dense    int64    `json:"first_dense_ns,omitempty"`
	Mix      int64    `json:"first_mix_ns,omitempty"`
	Text     int64    `json:"first_text_ns,omitempty"`
	Budget   uint64   `json:"cache_budget_bytes,omitempty"`
	Used     *uint64  `json:"cache_used_bytes,omitempty"`
	Elapsed  int64    `json:"elapsed_ns"`
	QPS      float64  `json:"qps"`
	Bytes    float64  `json:"bytes_per_op"`
	Allocs   float64  `json:"allocs_per_op"`
	Cases    []sample `json:"cases"`
}

func benchmark(path, layout string, rounds, workers, parallel int, dense bool, cache uint64) {
	cfg := bluge.DefaultConfig(path)
	measured := cfg.WithSearchParallelism(parallel)
	if cache > 0 {
		opt, ok := any(measured).(interface{ WithPostingCacheBytes(uint64) bluge.Config })
		if !ok {
			panic("this version does not support -cache-bytes")
		}
		measured = opt.WithPostingCacheBytes(cache)
	}
	r, err := bluge.OpenReader(measured)
	check(err)
	defer func() { check(r.Close()) }()
	cfg.DefaultSimilarity = ordinary{cfg.DefaultSimilarity}
	ref, err := bluge.OpenReader(cfg)
	check(err)
	defer func() { check(ref.Close()) }()
	live, err := r.Count()
	check(err)
	info := report{Layout: layout, Index: fingerprint(path), Live: live,
		Go: runtime.Version(), Procs: runtime.GOMAXPROCS(0), Parallel: parallel}
	suite, firstNS := cases, &info.First
	if dense {
		suite, firstNS = denseCases, &info.Dense
	} else if mixLayouts[layout] != nil {
		suite, firstNS = mixCases, &info.Mix
	} else if textLayouts[layout] != nil || layout == lexicalLayout {
		suite, firstNS = func() []workload { return textCases(layout) }, &info.Text
	}
	qs := suite()
	want := make([]page, len(qs))
	p := &probe{}
	start := nowNS()
	first := run(r, qs[0].req)
	*firstNS = nowNS() - start
	for i, q := range qs {
		want[i] = reference(ref, q.req)
		p.TopNSearch = q.req
		got := run(r, p)
		got.verify(q, want[i])
		s := sample{Name: q.name, Total: got.total, Digest: got.digest(), Times: make([]int64, rounds),
			Scored: p.c.ScoredCandidates(), Postings: p.c.TotalCandidates(), Partitions: p.c.Partitions()}
		if c, ok := any(p.c).(counters); ok {
			a, b, d := c.IDComparisons(), c.IDBlocksSkipped(), c.IDValuesLoaded()
			s.Compared, s.Skipped, s.Loaded = &a, &b, &d
		}
		info.Cases = append(info.Cases, s)
	}
	first.verify(qs[0], want[0])
	info.Segments = p.segments
	if cache > 0 {
		if p.cache == nil {
			panic("posting cache statistics unavailable")
		}
		used := p.cache.PostingCacheBytes()
		if used > cache {
			panic("posting cache exceeded its budget")
		}
		info.Budget, info.Used = cache, &used
	}
	measure(r, qs, want, info, 1, rounds)
	if workers > 1 {
		measure(r, qs, want, info, workers, rounds)
	}
}

func measure(r *bluge.Reader, qs []workload, want []page, out report, workers, rounds int) {
	out.Workers = workers
	type job struct{ i, round int }
	queue := make(chan job, rounds*len(qs))
	rng := rand.New(rand.NewPCG(0x42154eaa, 0xc4f14d63))
	for k := range rounds {
		for _, i := range rng.Perm(len(qs)) {
			queue <- job{i, k}
		}
	}
	close(queue)
	var ready, done sync.WaitGroup
	ready.Add(workers)
	done.Add(workers)
	gate := make(chan struct{})
	for range workers {
		go func() {
			defer done.Done()
			ready.Done()
			<-gate
			for j := range queue {
				q := qs[j.i]
				start := nowNS()
				got := run(r, q.req)
				out.Cases[j.i].Times[j.round] = nowNS() - start
				got.verify(q, want[j.i])
			}
		}()
	}
	ready.Wait()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := nowNS()
	close(gate)
	done.Wait()
	out.Elapsed = nowNS() - start
	runtime.ReadMemStats(&after)
	count := float64(rounds * len(qs))
	out.QPS = count * 1e9 / float64(out.Elapsed)
	out.Bytes = float64(after.TotalAlloc-before.TotalAlloc) / count
	out.Allocs = float64(after.Mallocs-before.Mallocs) / count
	for i := range out.Cases {
		s := &out.Cases[i]
		times := slices.Clone(s.Times)
		slices.Sort(times)
		s.P50, s.P95 = times[(rounds-1)/2], times[(95*rounds-1)/100]
	}
	check(json.NewEncoder(os.Stdout).Encode(out))
}
