// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package searcher

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/fy0/bluge/search"
	"github.com/fy0/bluge/search/similarity"
	"github.com/fy0/bluge/segment"
)

func TestPartitionEnds(t *testing.T) {
	for _, tc := range []struct {
		weights []uint64
		want    []int
	}{
		{[]uint64{5000, 5000, 5000, 5000}, []int{2, 4}},
		{[]uint64{0, 8200, 0, 8200, 8200}, []int{2, 4, 5}},
		{[]uint64{5000, 60000, 5000}, nil},
		{[]uint64{5000, 5000, 5000}, nil},
		{[]uint64{0, 0}, nil},
	} {
		var total uint64
		for _, n := range tc.weights {
			total += n
		}
		got := partitionEnds(tc.weights, total, min(4, int(total/minPartitionPostings)))
		if !slices.Equal(got, tc.want) {
			t.Errorf("weights %v got %v want %v", tc.weights, got, tc.want)
		}
	}
}

type partitionProbe struct {
	segment.PostingsIterator
	visit func() error
}

func (p partitionProbe) Count() uint64                               { return minPartitionPostings }
func (p partitionProbe) PartitionCount(any) int                      { return 2 }
func (p partitionProbe) PartitionWeight(int) uint64                  { return p.Count() }
func (p partitionProbe) Partition(int, int) segment.PostingsIterator { return p }
func (p partitionProbe) HasImpacts() bool                            { return true }
func (p partitionProbe) AdvanceShallow(uint64) (uint64, []segment.Impact, bool, error) {
	return 0, nil, false, p.visit()
}

func TestParallelTopNFailureAndBudget(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(2))
	failure := errors.New("reading partition")
	for _, cancelParent := range []bool{false, true} {
		ctx, cancel := context.WithCancelCause(context.Background())
		var seen atomic.Int32
		it := partitionProbe{visit: func() error {
			seen.Add(1)
			if reserveHelpers(1) {
				activeTopN.Add(-1)
				t.Error("reserved a helper above the limit")
			}
			if cancelParent {
				cancel(failure)
				return nil
			}
			return failure
		}}
		scorer := &similarity.BM25Scorer{}
		term := &TermSearcher{reader: it, scorer: scorer, options: search.SearcherOptions{Parallelism: 4}}
		p := wandPlan{total: 2 * minPartitionPostings, cursors: []wandTermCursor{{term: term, blocks: it, blockScorer: scorer}}}
		raw, used, err := p.runParallel(ctx, search.NewSearchContext(2, 0), search.RawTopNOptions{Size: 1})
		cancel(nil)
		want := failure
		if cancelParent {
			want = context.Canceled
		}
		if !used || !errors.Is(err, want) || len(raw.Matches) != 0 || seen.Load() != 2 || activeTopN.Load() != 0 {
			t.Fatalf("used=%v err=%v seen=%d active=%d", used, err, seen.Load(), activeTopN.Load())
		}
	}
}
