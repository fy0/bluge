// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package main

import (
	"slices"
	"testing"

	"github.com/fy0/bluge"
)

func TestIDBench(t *testing.T) {
	const n = 2208
	for _, name := range []string{"ordered", "permuted", "prefix", "short", "long", "churn", "shuffled", "notes", "articles"} {
		t.Run(name, func(t *testing.T) {
			layout := name
			if name == "shuffled" {
				layout = "churn"
			}
			path := t.TempDir()
			build(path, layout, n, name == "shuffled")
			cfg := bluge.DefaultConfig(path)
			r, err := bluge.OpenReader(cfg)
			check(err)
			defer r.Close()
			cfg.DefaultSimilarity = ordinary{cfg.DefaultSimilarity}
			ref, err := bluge.OpenReader(cfg)
			check(err)
			defer ref.Close()
			probe := &probe{}
			weights, qs := layouts[layout], append(cases(), denseCases()...)
			if mixLayouts[layout] != nil {
				weights, qs = mixLayouts[layout], mixCases()
			} else if textLayouts[layout] != nil {
				weights, qs = textLayouts[layout], textCases(layout)
			}
			var sizes []int64
			var pct, start int
			for _, weight := range weights {
				pct += weight
				end := n * pct / 100
				sizes = append(sizes, int64(end-start))
				start = end
			}
			live := uint64(n)
			if layout == "prefix" {
				live -= (n + 10) / 11
			} else if layout == "churn" {
				live -= (n + 11) / 17
			}
			if count, err := r.Count(); err != nil || count != live {
				t.Fatalf("got %d live documents, want %d, err %v", count, live, err)
			}
			for _, q := range qs {
				probe.TopNSearch = q.req
				want := reference(ref, q.req)
				got := run(r, probe)
				got.verify(q, want)
				if got.digest() != want.digest() || !slices.Equal(probe.segments, sizes) {
					t.Fatalf("%s: digest mismatch or changed layout", q.name)
				}
				if q.name == "tie/asc" && (got.total != live || got.hits[0].Score != got.hits[top-1].Score) {
					t.Fatal("expected a tie on every live document")
				}
				if q.name == "tail/asc" && got.total != 4 {
					t.Fatalf("unexpected rare-term count %d", got.total)
				}
			}
		})
	}
}
