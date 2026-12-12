// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package searcher

import (
	"container/heap"
	"math"

	"github.com/fy0/bluge/search"
)

const maxTieRun = 64

// When each new hit is strictly better than the last one, only the final K
// hits can survive. Keep their actual numbers (including holes from deletes)
// and update the heap once per run. Its older threshold is conservative.
type idTieRun struct {
	ids     search.IDComparator
	score   uint64
	count   int
	numbers [maxTieRun]uint64
}

func (s *rawTopNState) startRun(number uint64) {
	if s.run == nil {
		s.run = &idTieRun{}
	}
	r := s.run
	r.ids, r.score = s.ids, math.Float64bits(s.matches[0].Score)
	r.numbers[0], r.count = number, 1
}

func (r *idTieRun) append(reader search.Reader, number uint64, score float64, k int) bool {
	if math.Float64bits(score) != r.score || !r.ids.Contains(reader, number) || number <= r.numbers[(r.count-1)%k] {
		return false
	}
	r.numbers[r.count%k] = number
	r.count++
	return true
}

func (s *rawTopNState) flushRun() {
	r := s.run
	for j := 0; j < min(r.count, s.size); j++ {
		worst := s.matches[0]
		if math.Float64bits(worst.Score) != r.score {
			break
		}
		n := r.numbers[(r.count-1-j)%s.size]
		s.result.IDComparisons++
		cmp := r.ids.CompareCached(n, worst.SortValue[1])
		if s.order.IDDescending() {
			cmp = -cmp
		}
		if cmp > 0 || cmp == 0 && int(n)+1 >= worst.HitNumber {
			break
		}
		r.ids.ReplaceTie(worst, n)
		s.ties = true
		heap.Fix(s, 0)
	}
	r.count = 0
}
