// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package searcher

import (
	"github.com/fy0/bluge/search"
	"github.com/fy0/bluge/search/similarity"
	"github.com/fy0/bluge/segment"
)

// Evaluate the same expression for a document's scores and for a block's
// upper bounds. A child contributes one vote to its parent, even when it
// matched several terms. Keep the original order of floating-point sums.
type wandPlan struct {
	cursors   []wandTermCursor
	groups    []wandGroup
	values    []wandValue
	total     uint64
	hasBlocks bool
}

type wandGroup struct {
	inputs  []int
	output  int
	minimum int
	boost   float64
}

type wandValue struct {
	score   float64
	matched bool
}

func (p *wandPlan) slot() int {
	p.values = append(p.values, wandValue{})
	return len(p.values) - 1
}

// Check the entire tree before advancing any iterator. Mixed MUST/SHOULD,
// exclusions and custom scoring still need the ordinary searchers.
func (p *wandPlan) add(s search.Searcher) (int, bool) {
	switch q := s.(type) {
	case *TermSearcher:
		blocks, ok := q.reader.(segment.ImpactPostingsIterator)
		scorer, canScore := q.scorer.(impactScorer)
		if !ok || !canScore || !rawScoring(q.options) {
			return 0, false
		}
		// A missing term is a permanently false input, including when its
		// parent has a minimum greater than one.
		count := q.reader.Count()
		if count == 0 {
			return p.slot(), true
		}
		if blocks.HasImpacts() {
			p.hasBlocks = true
		} else {
			// Short lists have no impact table. In a mixed plan the next
			// posting bounds the empty gap before it.
			blocks = nil
		}
		slot := p.slot()
		p.total += count
		p.cursors = append(p.cursors, wandTermCursor{term: q, blocks: blocks, blockScorer: scorer, slot: slot})
		return slot, true
	case *BooleanSearcher:
		if q.mustNotSearcher != nil || (q.mustSearcher == nil) == (q.shouldSearcher == nil) {
			return 0, false
		}
		child := q.shouldSearcher
		if child == nil {
			child = q.mustSearcher
		}
		return p.group([]search.Searcher{child}, 1, q.scorer, q.options)
	case *DisjunctionSliceSearcher:
		return p.group(q.searchers, max(q.min, 1), q.scorer, q.options)
	case *ConjunctionSearcher:
		// Widely different list sizes favor seeking from the rarest term.
		// Comparable lists can intersect their masks before scoring.
		if len(q.searchers) > 1 {
			small, large := q.searchers[0].Count(), q.searchers[len(q.searchers)-1].Count()
			if len(q.searchers) > denseTerms || small < 128 || large/small >= 8 {
				return 0, false
			}
		}
		return p.group(q.searchers, len(q.searchers), q.scorer, q.options)
	}
	return 0, false
}

func rawScoring(opts search.SearcherOptions) bool {
	return !opts.Explain && !opts.IncludeTermVectors && opts.Score != optionScoringNone
}

func (p *wandPlan) group(children []search.Searcher, minimum int,
	scorer search.CompositeScorer, opts search.SearcherOptions) (int, bool) {
	composite, ok := scorer.(*similarity.CompositeSumScorer)
	if !ok || len(children) == 0 || !rawScoring(opts) {
		return 0, false
	}
	boost, ok := composite.ScoreCompositeSum(1)
	if !ok {
		return 0, false
	}
	if minimum == 1 && len(children) == 1 && boost == 1 {
		return p.add(children[0])
	}
	inputs := make([]int, len(children))
	for i, child := range children {
		inputs[i], ok = p.add(child)
		if !ok {
			return 0, false
		}
	}
	output := p.slot()
	p.groups = append(p.groups, wandGroup{inputs: inputs, output: output, minimum: minimum, boost: boost})
	return output, true
}

func (p *wandPlan) evaluate(score bool) wandValue {
	for i := range p.groups {
		g := &p.groups[i]
		count := 0
		var sum float64
		for _, slot := range g.inputs {
			v := p.values[slot]
			if v.matched {
				count++
				sum += v.score
			}
		}
		v := wandValue{matched: count >= g.minimum}
		if score && v.matched {
			v.score = sum * g.boost
		}
		p.values[g.output] = v
	}
	return p.values[len(p.values)-1]
}
