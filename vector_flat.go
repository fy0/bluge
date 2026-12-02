// Copyright (c) 2026 The Bluge Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0

package bluge

import (
	"container/heap"
	"math"
)

const (
	vectorBackendFlatName = "flat"
	maxVectorBlobSize     = 64 << 20
)

type flatVectorHitHeap []VectorHit

func (h flatVectorHitHeap) Len() int { return len(h) }

func (h flatVectorHitHeap) Less(first, second int) bool {
	return betterFlatVectorHit(h[second], h[first])
}

func (h flatVectorHitHeap) Swap(first, second int) { h[first], h[second] = h[second], h[first] }

func (h *flatVectorHitHeap) Push(value any) { *h = append(*h, value.(VectorHit)) }

func (h *flatVectorHitHeap) Pop() any {
	last := len(*h) - 1
	hit := (*h)[last]
	(*h)[last] = VectorHit{}
	*h = (*h)[:last]
	return hit
}

func betterFlatVectorHit(first, second VectorHit) bool {
	return first.Score > second.Score || (first.Score == second.Score && first.ID < second.ID)
}

func (h *flatVectorHitHeap) add(hit VectorHit, k int) {
	if len(*h) < k {
		*h = append(*h, hit)
		heap.Fix(h, len(*h)-1)
	} else if betterFlatVectorHit(hit, (*h)[0]) {
		(*h)[0] = hit
		heap.Fix(h, 0)
	}
}

func vectorScore(similarity VectorSimilarity, query, vector []float32) float64 {
	switch similarity {
	case VectorL2:
		var distance float64
		for i, value := range query {
			delta := float64(value) - float64(vector[i])
			distance += delta * delta
		}
		return -distance
	case VectorDot:
		var score float64
		for i, value := range query {
			score += float64(value) * float64(vector[i])
		}
		return score
	case VectorCosine:
		var dot, queryNorm, vectorNorm float64
		for i, value := range query {
			other := float64(vector[i])
			x := float64(value)
			dot += x * other
			queryNorm += x * x
			vectorNorm += other * other
		}
		if queryNorm == 0 || vectorNorm == 0 {
			return 0
		}
		return dot / math.Sqrt(queryNorm*vectorNorm)
	default:
		return math.Inf(-1)
	}
}
