// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package searcher

import (
	"context"
	"errors"
	"math"
	"math/rand"
	"testing"

	"github.com/fy0/bluge/search"
	"github.com/fy0/bluge/search/similarity"
	"github.com/fy0/bluge/segment"
)

type overriddenBM25 struct{ *similarity.BM25Scorer }

func (overriddenBM25) ScoreRawNorm(freq int, norm uint64) float64 {
	return float64(freq) + float64(norm)
}

func TestDenseScorePreservesOverride(t *testing.T) {
	var w denseWindow
	w.terms[0].scorer = overriddenBM25{}
	w.terms[0].freq[63] = 5
	w.terms[0].norm[63] = 7
	w.leaf[0] = &w.terms[0]
	w.masks[0], w.masks[1] = 1<<63, 1<<63
	p := &wandPlan{groups: []wandGroup{{inputs: []int{0}, output: 1, minimum: 1, boost: 1.5}}}
	if err := w.score(p, 1<<63); err != nil {
		t.Fatal(err)
	}
	if got := w.scores[1][63]; got != 18 {
		t.Fatalf("custom score %v, want 18", got)
	}
}

func TestDenseGroupMasks(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	var w denseWindow
	var g wandGroup
	var counts [64]int
	for i := range denseTerms {
		w.masks[i] = rng.Uint64()
		g.inputs = append(g.inputs, i)
		for j := range counts {
			if w.masks[i]&(1<<j) != 0 {
				counts[j]++
			}
		}
		for g.minimum = 1; g.minimum <= len(g.inputs)+1; g.minimum++ {
			mask := w.groupMask(&g)
			for j, n := range counts {
				if (mask&(1<<j) != 0) != (n >= g.minimum) {
					t.Fatalf("%d inputs, bit %d, %d matches, minimum %d", i+1, j, n, g.minimum)
				}
			}
		}
	}
}

type failedBatch struct{}

func (failedBatch) NextBatch([]segment.RawPosting) (int, error) { return 0, context.Canceled }

func TestDenseFillPropagatesErrors(t *testing.T) {
	term := denseTerm{reader: failedBatch{}, end: 1}
	_, _, err := term.fill(0)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("batch error: %v", err)
	}
}

func TestDensePruneNestedBounds(t *testing.T) {
	// (2 * (A AND B) OR C) * 0.5, with a permanently missing fourth
	// input. A stale value from the last WAND block must not revive it.
	p := wandPlan{
		values: make([]wandValue, 6),
		groups: []wandGroup{
			{inputs: []int{0, 1}, output: 2, minimum: 2, boost: 2},
			{inputs: []int{2, 3, 4}, output: 5, minimum: 1, boost: 0.5},
		},
	}
	p.values[4] = wandValue{score: 999, matched: true}
	for slot, weight := range map[int]float64{0: 1, 1: 2, 3: 10} {
		bm := similarity.NewBM25Scorer(weight, 0, 0, 1, search.NewExplanation(1, "idf"))
		p.cursors = append(p.cursors, wandTermCursor{slot: slot, blockScorer: bm})
	}
	l := p.limits()
	if l.n != 3 || l.limits[0].slot != 3 ||
		math.Abs(l.limits[0].without-3) > 1e-12 || math.Abs(l.limits[1].without-5) > 1e-12 {
		t.Fatalf("unexpected limits %+v", l)
	}
	var w denseWindow
	w.masks[0], w.masks[1], w.masks[3] = 0b0111, 0b1011, 0b1110
	for _, tc := range []struct {
		floor float64
		want  uint64
	}{
		{l.limits[0].without, 0b1111}, // a tie can still win by ID
		{math.Nextafter(l.limits[0].without, math.Inf(1)), 0b1110},
		{6, 0b0010},
	} {
		if got := l.filter(&w, 0b1111, tc.floor); got != tc.want {
			t.Fatalf("floor %g: got %b, want %b", tc.floor, got, tc.want)
		}
	}
	w.masks[3] = 0
	if l.filter(&w, 0b1111, 4) != 0 {
		t.Fatal("a required term is absent")
	}
	p.groups[0].boost = -1
	if p.limits().n != 0 {
		t.Fatal("pruned with a negative group boost")
	}
	p.groups[0].boost = 2
	p.cursors[0].blockScorer = overriddenBM25{}
	if p.limits().n != 0 {
		t.Fatal("used a bound inherited by a custom scorer")
	}
}
