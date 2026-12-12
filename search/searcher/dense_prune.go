// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package searcher

import (
	"math"

	"github.com/fy0/bluge/search/similarity"
)

// For each leaf, find the highest possible score without that term.
// Re-evaluate the original tree so nested minima, boosts and addition
// order stay intact. This scratch space is unused once we enter dense mode.
type denseLimit struct {
	without float64
	slot    int
}

type denseLimits struct {
	limits [denseTerms]denseLimit
	n      int
}

func (p *wandPlan) limits() denseLimits {
	var out denseLimits
	clear(p.values)
	for _, g := range p.groups {
		if !(g.boost > 0 && g.boost < math.Inf(1)) {
			return out
		}
	}
	for i := range p.cursors {
		c := &p.cursors[i]
		bm, ok := c.blockScorer.(*similarity.BM25Scorer)
		if !ok {
			return out
		}
		upper, ok := bm.MaxRawScore()
		if !ok {
			return out
		}
		p.values[c.slot] = wandValue{matched: true, score: upper}
	}
	for _, c := range p.cursors {
		p.values[c.slot].matched = false
		bound := p.evaluate(true)
		p.values[c.slot].matched = true
		if !bound.matched {
			continue // already required by the query
		}
		j := out.n
		for j > 0 && out.limits[j-1].without > bound.score {
			out.limits[j] = out.limits[j-1]
			j--
		}
		out.limits[j] = denseLimit{bound.score, c.slot}
		out.n++
	}
	return out
}

// Only restrict the ranking mask. A document that cannot enter the
// window may still contribute to the exact count.
func (l *denseLimits) filter(w *denseWindow, mask uint64, floor float64) uint64 {
	for i := 0; i < l.n && floor > l.limits[i].without; i++ {
		mask &= w.masks[l.limits[i].slot]
	}
	return mask
}
