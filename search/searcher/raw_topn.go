// Copyright (c) 2026 The Bluge Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0

package searcher

import (
	"container/heap"
	"context"
	"math"
	"math/bits"
	"sort"

	"github.com/fy0/bluge/search"
	"github.com/fy0/bluge/segment"
)

type rawCompositeScorer interface {
	ScoreCompositeSum(float64) (float64, bool)
}

type rawTopNState struct {
	visited uint64
	result  search.RawTopNResult
	matches search.DocumentMatchCollection
	context *search.Context
	size    int
	order   search.SortOrder
	fields  []string
	ids     search.IDComparator
	ties    bool
	run     *idTieRun
}

func (s *rawTopNState) init(opts search.RawTopNOptions) bool {
	if len(opts.Sort) > 0 && !opts.Sort.IsScoreDescending() {
		if !opts.Sort.IsScoreThenID() {
			return false
		}
		s.order = opts.Sort
		s.fields = opts.Sort.Fields()
	}
	s.size = opts.Size
	// A deep offset can greatly exceed the number of actual hits.
	s.matches = make(search.DocumentMatchCollection, 0, min(max(s.size, 0), 1024))
	return true
}

// The root is the worst retained hit. SortValue owns the ID bytes even
// after the DocValues reader moves on to another compressed chunk.
func (s *rawTopNState) Len() int { return len(s.matches) }
func (s *rawTopNState) Less(i, j int) bool {
	a, b := s.matches[i], s.matches[j]
	if a.Score != b.Score {
		return a.Score < b.Score
	}
	if s.order != nil {
		return s.order.Compare(a, b) > 0
	}
	return a.Number > b.Number
}
func (s *rawTopNState) Swap(i, j int) { s.matches[i], s.matches[j] = s.matches[j], s.matches[i] }
func (s *rawTopNState) Push(v any)    { s.matches = append(s.matches, v.(*search.DocumentMatch)) }
func (s *rawTopNState) Pop() any {
	last := len(s.matches) - 1
	m := s.matches[last]
	s.matches[last] = nil
	s.matches = s.matches[:last]
	return m
}

// Later postings lose natural-order ties. With an explicit ID key, a
// block at the current threshold may still contain a better hit.
func (s *rawTopNState) competitive(upper float64) bool {
	if len(s.matches) < s.size {
		return true
	}
	worst := s.matches[0].Score
	return upper > worst || (upper == worst && s.order != nil)
}

func (s *rawTopNState) competitiveBlock(reader search.Reader, first, end uint64, upper float64) (bool, error) {
	if !s.competitive(upper) {
		return false, nil
	}
	if s.order == nil || len(s.matches) < s.size ||
		math.Float64bits(upper) != math.Float64bits(s.matches[0].Score) {
		return true, nil
	}
	possible, err := s.ids.CanBeat(reader, first, end, s.matches[0].SortValue[1], s.order.IDDescending())
	if !possible && err == nil {
		s.result.IDBlocksSkipped++
	}
	return possible, err
}

func (s *rawTopNState) collectTie(reader search.Reader, n uint64) (bool, error) {
	worst := s.matches[0]
	cmp, known, err := s.ids.Compare(reader, n, worst.SortValue[1])
	if !known || err != nil {
		return false, err
	}
	s.result.IDComparisons++
	if s.order.IDDescending() {
		cmp = -cmp
	}
	if cmp < 0 || (cmp == 0 && int(n)+1 < worst.HitNumber) {
		if s.size <= maxTieRun && s.ids.Improving(s.order.IDDescending()) {
			s.startRun(n)
			return true, nil
		}
		s.ids.ReplaceTie(worst, n)
		s.ties = true
		heap.Fix(s, 0)
	}
	return true, nil
}

func (s *rawTopNState) collect(reader search.Reader, number uint64, score float64) error {
	s.result.ScoredCandidates++
	if s.run != nil && s.run.count != 0 {
		if s.run.append(reader, number, score, s.size) {
			return nil
		}
		s.flushRun()
	}
	if !s.competitive(score) {
		return nil
	}
	if s.order != nil && len(s.matches) == s.size &&
		math.Float64bits(score) == math.Float64bits(s.matches[0].Score) {
		if used, err := s.collectTie(reader, number); used || err != nil {
			return err
		}
	}
	match := s.context.DocumentMatchPool.Get()
	match.SetReader(reader)
	match.Number, match.Score = number, score
	match.HitNumber = int(number) + 1
	if s.order != nil {
		s.result.IDValuesLoaded++
		if err := match.LoadDocumentValues(s.context, s.fields); err != nil {
			return err
		}
		s.order.Compute(match)
	}
	if len(s.matches) < s.size {
		heap.Push(s, match)
	} else if s.order != nil && s.order.Compare(match, s.matches[0]) >= 0 {
		s.context.DocumentMatchPool.Put(match)
	} else {
		s.context.DocumentMatchPool.Put(s.matches[0])
		s.matches[0] = match
		heap.Fix(s, 0)
	}
	return nil
}

func (s *rawTopNState) finish() search.RawTopNResult {
	if s.run != nil {
		s.flushRun()
	}
	if s.ties {
		s.ids.FinishTies(s.matches)
	}
	sort.Sort(sort.Reverse(s))
	s.result.Matches = s.matches
	return s.result
}

type wandTermCursor struct {
	slot        int
	blockEnd    uint64
	upper       float64
	term        *TermSearcher
	blocks      segment.ImpactPostingsIterator
	blockScorer impactScorer
	posting     segment.Posting
}

func rawTopNContext(ctx context.Context, count uint64) error {
	if count&1023 == 0 {
		return ctx.Err()
	}
	return nil
}

func (c *wandTermCursor) nextBlock(target uint64) (bool, error) {
	if c.blocks != nil {
		end, impacts, exists, err := c.blocks.AdvanceShallow(target)
		if !exists || err != nil {
			return false, err
		}
		c.blockEnd, c.upper = end, math.Inf(1)
		if len(impacts) > 0 {
			c.upper = c.blockScorer.ScoreImpactUpperBound(impacts)
		}
		return true, nil
	}
	// A short list only needs one lookahead. visit already advanced it
	// unless we skipped the preceding block without counting its matches.
	if target == 0 || c.posting != nil && c.posting.Number() < target {
		next, err := c.term.reader.Next()
		if err != nil || next == nil {
			return false, err
		}
		c.posting = next
	}
	if c.posting == nil {
		return false, nil
	}
	if n := c.posting.Number(); n > target {
		c.blockEnd, c.upper = n-1, 0
	} else {
		c.blockEnd, c.upper = n, math.Inf(1)
	}
	return true, nil
}

func (p *wandPlan) blockBounds(target uint64) (uint64, wandValue, error) {
	end := uint64(math.MaxUint64)
	active := p.cursors[:0]
	for _, cursor := range p.cursors {
		// Other terms often have several blocks within this one's span.
		if target == 0 || target > cursor.blockEnd {
			exists, err := cursor.nextBlock(target)
			if err != nil {
				return 0, wandValue{}, err
			}
			if !exists {
				p.values[cursor.slot] = wandValue{}
				continue
			}
		}
		end = min(end, cursor.blockEnd)
		p.values[cursor.slot] = wandValue{score: cursor.upper, matched: true}
		active = append(active, cursor)
	}
	p.cursors = active
	return end, p.evaluate(true), nil
}

// Block-Max MAXSCORE partition. If the remaining low-impact clauses cannot
// win on their own, a competitive document must hit at least one removed
// clause. Re-evaluate the original expression (including boosts and minima)
// rather than subtracting rounded bounds. visit rebuilds the scratch values.
func (p *wandPlan) essentialMask(state *rawTopNState) uint64 {
	if len(state.matches) < state.size || len(p.cursors) < 2 || len(p.cursors) > denseTerms {
		return 0
	}
	var essential uint64
	for range len(p.cursors) - 1 {
		best := -1
		for i, c := range p.cursors {
			if p.values[c.slot].matched && (best < 0 || c.upper > p.cursors[best].upper) {
				best = i
			}
		}
		essential |= 1 << best
		p.values[p.cursors[best].slot] = wandValue{}
		remaining := p.evaluate(true)
		if !remaining.matched || !state.competitive(remaining.score) {
			return essential
		}
	}
	return 0
}

func (p *wandPlan) hitsEssential(candidate, mask uint64) bool {
	for ; mask != 0; mask &= mask - 1 {
		posting := p.cursors[bits.TrailingZeros64(mask)].posting
		if posting != nil && posting.Number() == candidate {
			return true
		}
	}
	return false
}

func (p *wandPlan) advance(target uint64) error {
	for i := range p.cursors {
		cursor := &p.cursors[i]
		if cursor.posting == nil || cursor.posting.Number() < target {
			posting, err := cursor.term.reader.Advance(target)
			if err != nil {
				return err
			}
			cursor.posting = posting
		}
	}
	return nil
}

func (p *wandPlan) candidate(end uint64) uint64 {
	candidate := uint64(math.MaxUint64)
	for i := range p.cursors {
		posting := p.cursors[i].posting
		if posting != nil && posting.Number() <= end {
			candidate = min(candidate, posting.Number())
		}
	}
	return candidate
}

func (p *wandPlan) visit(candidate uint64, score bool) (wandValue, error) {
	for i := range p.cursors {
		cursor := &p.cursors[i]
		if cursor.posting == nil || cursor.posting.Number() != candidate {
			p.values[cursor.slot] = wandValue{}
			continue
		}
		v := wandValue{matched: true}
		if score {
			v.score = cursor.term.scorePosting(cursor.posting)
		}
		p.values[cursor.slot] = v
		next, err := cursor.term.reader.Next()
		if err != nil {
			return wandValue{}, err
		}
		cursor.posting = next
	}
	return p.evaluate(score), nil
}

func (p *wandPlan) collectBlock(ctx context.Context, state *rawTopNState, end uint64, score bool) error {
	var essential uint64
	if score {
		essential = p.essentialMask(state)
	}
	for {
		candidate := p.candidate(end)
		if candidate == math.MaxUint64 {
			return nil
		}
		rank := score && (essential == 0 || p.hitsEssential(candidate, essential))
		match, err := p.visit(candidate, rank)
		if err != nil {
			return err
		}
		if match.matched {
			state.result.MatchCount++
			if rank {
				if err := state.collect(p.cursors[0].term.indexReader, candidate, match.score); err != nil {
					return err
				}
			}
		}
		state.visited++
		if err := rawTopNContext(ctx, state.visited); err != nil {
			return err
		}
	}
}

func (p *wandPlan) denseCandidate() bool {
	return len(p.cursors) > 1 && len(p.cursors) <= denseTerms &&
		len(p.groups) > 0 && len(p.values) <= denseSlots && p.total >= 1024
}

func (p *wandPlan) run(ctx context.Context, sc *search.Context, opts search.RawTopNOptions) (search.RawTopNResult, bool, error) {
	// Preserve the ordinary traversal for queries made up entirely of
	// short lists. No cursor has been advanced yet.
	if !p.hasBlocks {
		return search.RawTopNResult{}, false, nil
	}
	if p.denseCandidate() && parallelCandidate(p.cursors[0].term.options.Parallelism, p.total, opts) {
		return p.runParallel(ctx, sc, opts)
	}
	return p.runSerial(ctx, sc, opts)
}

func (s *rawTopNState) needsCount(opts search.RawTopNOptions) bool {
	return opts.Count && (opts.CountThreshold == 0 || s.result.MatchCount <= opts.CountThreshold)
}

func (p *wandPlan) runSerial(ctx context.Context, sc *search.Context, opts search.RawTopNOptions) (search.RawTopNResult, bool, error) {
	state := rawTopNState{context: sc}
	if opts.Size <= 0 || len(p.cursors) == 0 || !state.init(opts) {
		return state.result, false, nil
	}
	state.result.TotalCandidates = p.total
	var target uint64
	// Sample the initial blocks before trading impact skipping for batch
	// decoding. Avoid allocating per-clause buffers for small or wide queries.
	tryDense := p.denseCandidate()
	var blocks, losing int
	for len(p.cursors) > 0 {
		if err := ctx.Err(); err != nil {
			return state.result, true, err
		}
		end, bound, err := p.blockBounds(target)
		if err != nil {
			return state.result, true, err
		}
		if !bound.matched {
			break
		}
		// If an exact total is requested, enumerate a losing block without
		// scoring it. Count only documents that satisfy every group threshold.
		score, err := state.competitiveBlock(p.cursors[0].term.indexReader, target, end, bound.score)
		if err != nil {
			return state.result, true, err
		}
		blocks++
		if !score {
			losing++
		}
		if score || state.needsCount(opts) {
			if err := p.advance(target); err != nil {
				return state.result, true, err
			}
			if err := p.collectBlock(ctx, &state, end, score); err != nil {
				return state.result, true, err
			}
			if tryDense && state.visited >= 256 {
				tryDense = false
				used, err := p.tryDense(ctx, &state, score, losing, blocks)
				if err != nil {
					return state.result, true, err
				}
				if used {
					return state.finish(), true, nil
				}
			}
		}
		if end == math.MaxUint64 {
			break
		}
		target = end + 1
	}
	return state.finish(), true, nil
}

func (p *wandPlan) tryDense(ctx context.Context, state *rawTopNState, score bool, losing, blocks int) (bool, error) {
	if !score || len(p.cursors) < 2 || losing*8 > blocks {
		return false, nil
	}
	return p.collectDense(ctx, state)
}
