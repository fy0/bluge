// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

// Command holdout compares identical snapshots with a fixed shuffled workload.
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
	"sync/atomic"

	"github.com/fy0/bluge"
)

var (
	base     = flag.String("index", "", "directory of the generated indexes")
	create   = flag.Bool("build", false, "create the index directory and exit")
	docs     = flag.Int("docs", 120000, "documents per layout at build time")
	rounds   = flag.Int("rounds", 20, "timed passes over all cases in each mode")
	workers  = flag.Int("workers", 8, "concurrent requests after the serial run (1 for serial only)")
	parallel = flag.Int("parallel", 1, "maximum in-query parallelism (requires library support above 1)")
	reverse  = flag.Bool("reverse", false, "measure layouts in reverse order to check for time-dependent effects")
	only     = flag.String("layout", "", "measure only one layout (even, skew, deleted) in this process")
	noTies   = flag.Bool("without-ties", false, "omit both constant-score tag queries, including warm-up")
)

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func main() {
	flag.Parse()
	if *base == "" || *rounds < 1 || *workers < 1 || *parallel < 1 || *docs < 1000 {
		flag.Usage()
		os.Exit(2)
	}
	order := layouts
	if *only != "" {
		i := slices.IndexFunc(layouts, func(l layout) bool { return l.name == *only })
		if i < 0 || *create {
			panic("-layout requires an existing even, skew or deleted layout")
		}
		order = layouts[i : i+1]
	}
	if *reverse {
		order = slices.Clone(order)
		slices.Reverse(order)
	}
	if *create {
		check(os.Mkdir(*base, 0700))
	}
	for _, l := range order {
		path := filepath.Join(*base, l.name)
		if *create {
			build(path, l, *docs)
		} else {
			benchmark(path, l.name)
		}
	}
}

// Include file names, lengths and bytes to catch accidental rebuilds between
// versions. Ignore platform lock files. Neither hash calculation nor build
// time is part of search timing.
func fingerprint(path string) string {
	files, err := os.ReadDir(path)
	check(err)
	h := sha256.New()
	n := 0
	for _, entry := range files {
		if ext := filepath.Ext(entry.Name()); ext != ".snp" && ext != ".seg" {
			continue
		}
		info, err := entry.Info()
		check(err)
		fmt.Fprintf(h, "%s %d\n", entry.Name(), info.Size())
		f, err := os.Open(filepath.Join(path, entry.Name()))
		check(err)
		_, err = io.Copy(h, f)
		check(err)
		check(f.Close())
		n++
	}
	if n == 0 {
		panic("no index files")
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

type sample struct {
	Name        string  `json:"name"`
	Total       uint64  `json:"total"`
	Digest      string  `json:"digest"`
	RawPostings uint64  `json:"raw_postings"`
	RawScored   uint64  `json:"raw_scored"`
	Partitions  int     `json:"partitions"`
	P50         int64   `json:"p50_ns"`
	P95         int64   `json:"p95_ns"`
	Times       []int64 `json:"times_ns"`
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
	Elapsed  int64    `json:"elapsed_ns"`
	QPS      float64  `json:"qps"`
	Bytes    float64  `json:"bytes_per_op"`
	Mallocs  float64  `json:"allocs_per_op"`
	Cases    []sample `json:"cases"`
}

func benchmark(path, name string) {
	cfg := bluge.DefaultConfig(path)
	if p, ok := any(cfg).(interface{ WithSearchParallelism(int) bluge.Config }); ok {
		cfg = p.WithSearchParallelism(*parallel)
	} else if *parallel != 1 {
		panic("library lacks WithSearchParallelism")
	}
	r, err := bluge.OpenReader(cfg)
	check(err)
	defer func() { check(r.Close()) }()
	refCfg := bluge.DefaultConfig(path)
	refCfg.DefaultSimilarity = referenceBM25{refCfg.DefaultSimilarity}
	ref, err := bluge.OpenReader(refCfg)
	check(err)
	defer func() { check(ref.Close()) }()

	qs := cases()
	if *noTies {
		qs = slices.DeleteFunc(qs, func(q workload) bool {
			return q.name == "ties/score" || q.name == "ties/score+id"
		})
	}
	probe := &snapshotProbe{}
	live, err := r.Count()
	check(err)
	info := report{Layout: name, Index: fingerprint(path), Live: live, Go: runtime.Version(),
		Procs: runtime.GOMAXPROCS(0), Parallel: *parallel, Cases: make([]sample, len(qs))}
	want := make([]result, len(qs))
	for i, q := range qs {
		want[i] = run(ref, q.req)
		// Observe path selection during warm-up only. Concurrent searches
		// run the original request and may have fewer workers available.
		probe.TopNSearch = q.req
		run(r, probe).validate(want[i], q.name)
		info.Cases[i] = sample{Name: q.name, Total: want[i].count, Digest: want[i].digest(), Times: make([]int64, *rounds),
			RawPostings: probe.collector.TotalCandidates(), RawScored: probe.collector.ScoredCandidates()}
		if stats, ok := any(probe.collector).(interface{ Partitions() int }); ok {
			info.Cases[i].Partitions = stats.Partitions()
		}
	}
	info.Segments = probe.segments
	measure(r, qs, want, info, 1)
	if *workers > 1 {
		measure(r, qs, want, info, *workers)
	}
}

func measure(r *bluge.Reader, qs []workload, want []result, out report, n int) {
	out.Workers = n
	rng := rand.New(rand.NewPCG(0x63ac9e77, 0x13c4b8d9))
	order := make([]int, 0, *rounds*len(qs))
	for range *rounds {
		order = append(order, rng.Perm(len(qs))...)
	}
	var next atomic.Int64
	var ready, done sync.WaitGroup
	ready.Add(n)
	done.Add(n)
	gate := make(chan struct{})
	for range n {
		go func() {
			defer done.Done()
			ready.Done()
			<-gate
			for {
				j := int(next.Add(1) - 1)
				if j >= len(order) {
					return
				}
				i := order[j]
				start := nowNS()
				got := run(r, qs[i].req)
				out.Cases[i].Times[j/len(qs)] = nowNS() - start
				got.validate(want[i], qs[i].name)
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
	total := float64(len(order))
	out.QPS = total * 1e9 / float64(out.Elapsed)
	out.Bytes = float64(after.TotalAlloc-before.TotalAlloc) / total
	out.Mallocs = float64(after.Mallocs-before.Mallocs) / total
	for i := range out.Cases {
		m := &out.Cases[i]
		sorted := slices.Clone(m.Times)
		slices.Sort(sorted)
		m.P50 = sorted[(len(sorted)-1)/2]
		m.P95 = sorted[(95*len(sorted)-1)/100]
	}
	check(json.NewEncoder(os.Stdout).Encode(out))
}
