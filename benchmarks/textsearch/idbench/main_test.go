// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package main

import (
	"testing"

	"github.com/fy0/bluge"
)

func TestIDBench(t *testing.T) {
	const n = 2208
	for layout := range layouts {
		t.Run(layout, func(t *testing.T) {
			path := t.TempDir()
			build(path, layout, n)
			cfg := bluge.DefaultConfig(path)
			r, err := bluge.OpenReader(cfg)
			check(err)
			defer r.Close()
			cfg.DefaultSimilarity = ordinary{cfg.DefaultSimilarity}
			ref, err := bluge.OpenReader(cfg)
			check(err)
			defer ref.Close()
			probe := &probe{}
			live := uint64(n)
			if layout == "prefix" {
				live -= (n + 10) / 11
			}
			for _, q := range append(cases(), denseCases()...) {
				probe.TopNSearch = q.req
				want := reference(ref, q.req)
				got := run(r, probe)
				got.verify(q, want)
				if got.digest() != want.digest() || len(probe.segments) != len(layouts[layout]) {
					t.Fatalf("%s: digest mismatch or changed layout", q.name)
				}
				if q.name == "tie/asc" && (got.total != live || got.hits[0].Score != got.hits[top-1].Score) {
					t.Fatal("expected a tie on every live document")
				}
			}
		})
	}
}
