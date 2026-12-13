// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package searcher

import (
	"context"
	"math"
	"math/bits"
	"sync"

	"github.com/fy0/bluge/internal/scoreblock"
	"github.com/fy0/bluge/search/similarity"
	"github.com/fy0/bluge/segment"
)

// Once most blocks need scoring, work one machine word of document numbers
// at a time. A query that cannot use the bounded workspace stays on WAND.
const denseTerms = 16
const denseSlots = 32

type batchProvider interface {
	PostingBatchReader() segment.PostingBatchReader
}

type denseTerm struct {
	reader   segment.PostingBatchReader
	scorer   rawNormScorer
	batch    [64]segment.RawPosting
	pos, end int
	freq     [64]int
	norm     [64]uint64
	column   scoreblock.View
	stream   scoreblock.Stream
	base     uint64
}

type denseWindow struct {
	terms  [denseTerms]denseTerm
	leaf   [denseSlots]*denseTerm
	masks  [denseSlots]uint64
	scores [denseSlots][64]float64
}

var densePool = sync.Pool{New: func() any { return new(denseWindow) }}

func (w *denseWindow) release(n int) {
	for i := range n {
		w.terms[i].reader = nil
		w.terms[i].scorer = nil
		w.terms[i].column = scoreblock.View{}
		w.terms[i].stream.Release()
	}
	clear(w.masks[:])
	clear(w.leaf[:])
	densePool.Put(w)
}

// Each cursor already points at its first unconsumed posting. Copy it
// before asking for another batch, since Next reuses the posting object.
func (w *denseWindow) init(p *wandPlan) bool {
	for i, c := range p.cursors {
		t := &w.terms[i]
		t.pos, t.end = 0, 0
		if c.posting == nil {
			continue
		}
		provider, ok := c.term.reader.(batchProvider)
		raw, hasNorm := c.posting.(rawNormPosting)
		if !ok || !hasNorm {
			return false
		}
		t.reader = provider.PostingBatchReader()
		if t.reader == nil {
			return false
		}
		t.scorer = c.blockScorer
		t.batch[0] = segment.RawPosting{Number: c.posting.Number(), Frequency: c.posting.Frequency(), Norm: raw.NormUint64()}
		t.end = 1
		w.leaf[c.slot] = t
	}
	return true
}

func (t *denseTerm) fill(base uint64) (mask, next uint64, err error) {
	if t.column.Valid() || t.stream.Valid() {
		// The first scalar posting belongs to the unconsumed suffix.
		// Never replay earlier hits from this same aligned block.
		first := t.batch[0].Number
		if first >= base+64 {
			return 0, first, nil
		}
		t.base = base
		if t.stream.Valid() {
			mask, next = t.stream.Mask(base)
		} else {
			mask, next = t.column.Mask(base)
		}
		if first > base {
			mask &= math.MaxUint64 << (first - base)
		}
		return mask, next, nil
	}
	for t.pos < t.end {
		posting := &t.batch[t.pos]
		bit := posting.Number - base
		if bit >= 64 {
			return mask, posting.Number, nil
		}
		mask |= uint64(1) << bit
		t.freq[bit], t.norm[bit] = posting.Frequency, posting.Norm
		t.pos++
		if t.pos == t.end {
			t.end, err = t.reader.NextBatch(t.batch[:])
			if err != nil {
				return 0, 0, err
			}
			t.pos = 0
		}
	}
	return mask, math.MaxUint64, nil
}

// Count a child group once, even if several of its leaves matched. The
// common OR and 2-of-N cases need only one and two machine words respectively.
func (w *denseWindow) groupMask(g *wandGroup) uint64 {
	if g.minimum > len(g.inputs) {
		return 0
	}
	if g.minimum == len(g.inputs) {
		all := uint64(math.MaxUint64)
		for _, i := range g.inputs {
			all &= w.masks[i]
		}
		return all
	}
	var one, two uint64
	switch g.minimum {
	case 1:
		for _, i := range g.inputs {
			one |= w.masks[i]
		}
		return one
	case 2:
		for _, i := range g.inputs {
			two |= one & w.masks[i]
			one |= w.masks[i]
		}
		return two
	default:
		var atLeast [denseSlots + 1]uint64
		atLeast[0] = math.MaxUint64
		for j, i := range g.inputs {
			for k := min(g.minimum, j+1); k > 0; k-- {
				atLeast[k] |= atLeast[k-1] & w.masks[i]
			}
		}
		return atLeast[g.minimum]
	}
}

// Defer scoring until all group thresholds are known. Sum in the same
// child order as the ordinary scorer, including nested boosts.
func (w *denseWindow) score(p *wandPlan, matches uint64) error {
	for j := range p.groups {
		g := &p.groups[j]
		active := matches & w.masks[g.output]
		if active == 0 {
			continue
		}
		sums := &w.scores[g.output]
		clear(sums[:])
		for _, slot := range g.inputs {
			mask := active & w.masks[slot]
			if t := w.leaf[slot]; t != nil {
				if t.stream.Valid() && mask != 0 {
					if err := t.stream.Read(t.base, mask, &t.freq, &t.norm); err != nil {
						return err
					}
				}
				if t.column.Valid() {
					for ; mask != 0; mask &= mask - 1 {
						bit := bits.TrailingZeros64(mask)
						freq, norm := t.column.Value(t.base + uint64(bit))
						sums[bit] += t.scorer.ScoreRawNorm(freq, norm)
					}
					continue
				}
				// Only the exact built-in type can bypass ScoreRawNorm.
				// A wrapper may override it while embedding the same scorer.
				if bm, ok := t.scorer.(*similarity.BM25Scorer); ok {
					bm.AddRawNormScores(sums, mask, &t.freq, &t.norm)
					continue
				}
				for ; mask != 0; mask &= mask - 1 {
					bit := bits.TrailingZeros64(mask)
					sums[bit] += t.scorer.ScoreRawNorm(t.freq[bit], t.norm[bit])
				}
			} else {
				for ; mask != 0; mask &= mask - 1 {
					bit := bits.TrailingZeros64(mask)
					sums[bit] += w.scores[slot][bit]
				}
			}
		}
		if g.boost != 1 {
			for ; active != 0; active &= active - 1 {
				sums[bits.TrailingZeros64(active)] *= g.boost
			}
		}
	}
	return nil
}

func (w *denseWindow) prepareScoring(ctx context.Context, p *wandPlan) error {
	for j, c := range p.cursors {
		t := &w.terms[j]
		if r, ok := t.reader.(interface {
			ScoringColumn(context.Context, any, string) (scoreblock.View, error)
		}); ok {
			var err error
			t.column, err = r.ScoringColumn(ctx, c.term.indexReader, c.term.queryTerm)
			if err != nil {
				return err
			}
		}
		if !t.column.Valid() {
			if r, ok := t.reader.(interface{ ScoringStream(*scoreblock.Stream) }); ok {
				r.ScoringStream(&t.stream)
			}
		}
	}
	return nil
}

func (p *wandPlan) collectDense(ctx context.Context, state *rawTopNState) (bool, error) {
	w := densePool.Get().(*denseWindow)
	defer w.release(len(p.cursors))
	if !w.init(p) {
		return false, nil
	}
	if err := w.prepareScoring(ctx, p); err != nil {
		return true, err
	}
	root := len(p.values) - 1
	limits := p.limits()
	next := p.candidate(math.MaxUint64)
	for next != math.MaxUint64 {
		if err := ctx.Err(); err != nil {
			return true, err
		}
		base := next &^ 63
		next = math.MaxUint64
		for i, c := range p.cursors {
			mask, after, err := w.terms[i].fill(base)
			if err != nil {
				return true, err
			}
			next = min(next, after)
			w.masks[c.slot] = mask
		}
		for i := range p.groups {
			g := &p.groups[i]
			w.masks[g.output] = w.groupMask(g)
		}
		matches := w.masks[root]
		if matches == 0 {
			continue
		}
		state.result.MatchCount += uint64(bits.OnesCount64(matches))
		// The threshold can only increase within the window. Keep equal
		// scores for ID comparison and count every score already computed.
		floor := math.Inf(-1)
		if len(state.matches) == state.size {
			floor = state.matches[0].Score
			matches = limits.filter(w, matches, floor)
			if matches == 0 {
				continue
			}
		}
		if err := w.score(p, matches); err != nil {
			return true, err
		}
		for ; matches != 0; matches &= matches - 1 {
			bit := bits.TrailingZeros64(matches)
			score := w.scores[root][bit]
			if score < floor {
				state.result.ScoredCandidates++
				continue
			}
			if err := state.collect(p.cursors[0].term.indexReader, base+uint64(bit), score); err != nil {
				return true, err
			}
		}
	}
	return true, nil
}
