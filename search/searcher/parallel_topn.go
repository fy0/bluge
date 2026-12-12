// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package searcher

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/fy0/bluge/search"
	"github.com/fy0/bluge/search/similarity"
	"github.com/fy0/bluge/segment"
)

// Partition borrows the existing segment decoders in [first,end). Views
// from the same term must be disjoint and may only move forward.
type partitionedPostings interface {
	PartitionCount(owner any) int
	PartitionWeight(int) uint64
	Partition(first, end int) segment.PostingsIterator
}

// Keep the cost of local heaps and independent workspaces bounded. Require
// thousands of inputs per task even for very small requested windows.
const minPartitionPostings = 8192
const maxParallelWindow = 256

var activeTopN atomic.Int64

func parallelCandidate(n int, total uint64, opts search.RawTopNOptions) bool {
	return n > 1 && total >= 2*minPartitionPostings && opts.Size > 0 && opts.Size <= maxParallelWindow &&
		(len(opts.Sort) == 0 || opts.Sort.IsScoreDescending() || opts.Sort.IsScoreThenID())
}

// Callers never queue. Count even a large search that cannot get a helper
// until its serial work completes, so new searches back off under load.
func reserveHelpers(n int) bool {
	busy := activeTopN.Load()
	return n > 0 && busy+int64(n) <= int64(runtime.GOMAXPROCS(0)) &&
		activeTopN.CompareAndSwap(busy, busy+int64(n))
}

// Divide by the actual posting counts of the query terms. Segment byte
// sizes and document counts are poor estimates for clustered terms.
func partitionEnds(weights []uint64, total uint64, workers int) []int {
	var largest uint64
	for _, n := range weights {
		largest = max(largest, n)
	}
	if workers < 2 || largest >= total || total-largest < max(minPartitionPostings, total/5) {
		return nil
	}
	ends := make([]int, 0, workers)
	var accumulated uint64
	for j, n := range weights {
		accumulated += n
		if j+1 == len(weights) || workers == 1 {
			break
		}
		target := total / uint64(workers)
		if accumulated < minPartitionPostings || (accumulated < target && target-accumulated > weights[j+1]/2) {
			continue
		}
		if total-accumulated < minPartitionPostings {
			break
		}
		ends = append(ends, j+1)
		total -= accumulated
		workers--
		accumulated = 0
	}
	return append(ends, len(weights))
}

func (p *wandPlan) partitionWeights() []uint64 {
	var weights []uint64
	for _, c := range p.cursors {
		if _, ok := c.term.scorer.(*similarity.BM25Scorer); !ok {
			return nil
		}
		parts, ok := c.term.reader.(partitionedPostings)
		if !ok {
			return nil
		}
		// Let the iterator check ownership. A custom Reader need not be
		// comparable or thread-safe.
		count := parts.PartitionCount(c.term.indexReader)
		if count < 2 || parts.PartitionCount(p.cursors[0].term.indexReader) != count {
			return nil
		}
		if weights == nil {
			weights = make([]uint64, count)
		} else if len(weights) != count {
			return nil
		}
		for i := range weights {
			weights[i] += parts.PartitionWeight(i)
		}
	}
	return weights
}

// Reuse globally normalized scorers, group topology and child ordering.
// Only the mutable cursor, scratch space and document pool are private.
func (p *wandPlan) partition(first, end int) (wandPlan, error) {
	part := wandPlan{groups: p.groups, values: make([]wandValue, len(p.values)), cursors: slices.Clone(p.cursors)}
	terms := make([]TermSearcher, len(p.cursors))
	for j, c := range p.cursors {
		it := c.term.reader.(partitionedPostings).Partition(first, end)
		blocks, ok := it.(segment.ImpactPostingsIterator)
		if !ok {
			return wandPlan{}, errors.New("partition lacks impact iterator")
		}
		terms[j] = *c.term
		terms[j].reader = it
		part.cursors[j].term = &terms[j]
		if c.blocks != nil {
			part.cursors[j].blocks = blocks
		}
		part.total += it.Count()
	}
	return part, nil
}

func (p *wandPlan) serial(ctx context.Context, sc *search.Context, opts search.RawTopNOptions) (search.RawTopNResult, bool, error) {
	if len(p.groups) == 0 && len(p.cursors) == 1 {
		return p.cursors[0].term.rawTopNSerial(ctx, sc, opts)
	}
	return p.runSerial(ctx, sc, opts)
}

func (p *wandPlan) runParallel(ctx context.Context, sc *search.Context, opts search.RawTopNOptions) (search.RawTopNResult, bool, error) {
	activeTopN.Add(1)
	defer activeTopN.Add(-1)
	available := runtime.GOMAXPROCS(0) - int(activeTopN.Load())
	if available <= 0 {
		return p.serial(ctx, sc, opts)
	}
	weights := p.partitionWeights()
	n := min(p.cursors[0].term.options.Parallelism, len(weights), available+1, int(p.total/minPartitionPostings))
	ends := partitionEnds(weights, p.total, n)
	helpers := len(ends) - 1
	if !reserveHelpers(helpers) {
		return p.serial(ctx, sc, opts)
	}
	defer activeTopN.Add(-int64(helpers))
	return p.collectPartitions(ctx, sc, opts, ends)
}

func (p *wandPlan) collectPartitions(parent context.Context, sc *search.Context,
	opts search.RawTopNOptions, ends []int) (search.RawTopNResult, bool, error) {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	results := make([]search.RawTopNResult, len(ends))
	var wg sync.WaitGroup
	run := func(j, first int, local *search.Context) {
		part, err := p.partition(first, ends[j])
		if err != nil {
			cancel(err)
			return
		}
		result, used, err := part.serial(ctx, local, opts)
		if err != nil {
			cancel(err)
			return
		}
		if !used {
			cancel(errors.New("partition rejected raw top-N after collection started"))
			return
		}
		results[j] = result
	}
	for j := 1; j < len(ends); j++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			run(j, ends[j-1], search.NewSearchContext(opts.Size+1, len(opts.Sort)))
		}()
	}
	run(0, 0, sc)
	wg.Wait()
	if err := parent.Err(); err != nil {
		return search.RawTopNResult{}, true, err
	}
	if err := context.Cause(ctx); err != nil {
		return search.RawTopNResult{}, true, err
	}
	return mergePartitions(results, opts), true, nil
}

func mergePartitions(parts []search.RawTopNResult, opts search.RawTopNOptions) search.RawTopNResult {
	out := search.RawTopNResult{Partitions: len(parts)}
	for _, part := range parts {
		out.MatchCount += part.MatchCount
		out.ScoredCandidates += part.ScoredCandidates
		out.TotalCandidates += part.TotalCandidates
		out.IDComparisons += part.IDComparisons
		out.IDBlocksSkipped += part.IDBlocksSkipped
		out.IDValuesLoaded += part.IDValuesLoaded
		out.Matches = append(out.Matches, part.Matches...)
	}
	// Keep the same tie breaker as each local heap, including the uint64
	// document number for score-only searches on 32-bit platforms.
	state := rawTopNState{matches: out.Matches, result: out}
	if opts.Sort.IsScoreThenID() {
		state.order = opts.Sort
	}
	out = state.finish()
	if len(out.Matches) > opts.Size {
		clear(out.Matches[opts.Size:])
		out.Matches = out.Matches[:opts.Size]
	}
	return out
}
