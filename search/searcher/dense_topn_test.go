// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package searcher

import (
	"context"
	"errors"
	"math/rand"
	"testing"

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
	w.score(p, 1<<63)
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
