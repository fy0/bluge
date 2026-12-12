// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package searcher

import (
	"context"
	"errors"
	"math/rand"
	"testing"

	"github.com/fy0/bluge/segment"
)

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
