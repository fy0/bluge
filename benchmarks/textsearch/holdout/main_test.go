// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package main

import (
	"slices"
	"testing"

	"github.com/fy0/bluge"
)

func TestHoldout(t *testing.T) {
	const n = 2000
	for _, l := range layouts {
		t.Run(l.name, func(t *testing.T) {
			path := t.TempDir()
			build(path, l, n)
			cfg := bluge.DefaultConfig(path)
			r, err := bluge.OpenReader(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			cfg.DefaultSimilarity = referenceBM25{cfg.DefaultSimilarity}
			ref, err := bluge.OpenReader(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer ref.Close()

			workloads := cases()
			p := &snapshotProbe{TopNSearch: workloads[0].req}
			run(r, p)
			wantSizes := []int64{250, 250, 250, 250, 250, 250, 250, 250}
			if l.name != "even" {
				wantSizes = []int64{40, 160, 20, 880, 60, 80, 140, 620}
			}
			if !slices.Equal(p.segments, wantSizes) {
				t.Fatalf("segment lengths %v, want %v", p.segments, wantSizes)
			}

			var live, cluster uint64
			for i := range n {
				if l.deletes && i%13 == 3 {
					continue
				}
				live++
				if i < n/5 || i >= 9*n/10 {
					cluster++
				}
			}
			if got, err := r.Count(); err != nil || got != live {
				t.Fatalf("live %d, want %d, err %v", got, live, err)
			}
			for _, q := range workloads {
				want := run(ref, q.req)
				got := run(r, q.req)
				got.validate(want, q.name)
				if got.digest() != want.digest() {
					t.Fatalf("%s: ID or score digest differs", q.name)
				}
				if (q.name == "cluster/score" || q.name == "cluster/score+id") && got.count != cluster {
					t.Fatalf("%s: got %d, want %d", q.name, got.count, cluster)
				}
			}
		})
	}
}
