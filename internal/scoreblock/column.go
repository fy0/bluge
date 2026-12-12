// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

// Package scoreblock stores the scoring inputs of one frequent term in
// immutable, document-aligned columns. A zero View denotes a cache miss.
package scoreblock

import (
	"context"
	"math"
	"unsafe"

	"github.com/fy0/bluge/segment"
)

type block struct {
	mask uint64
	freq [64]uint8
	norm [64]uint16
}

type View struct{ blocks []block }

func (v View) Valid() bool { return v.blocks != nil }

func (v View) Mask(base uint64) (uint64, uint64) {
	if base/64 >= uint64(len(v.blocks)) {
		return 0, math.MaxUint64
	}
	return v.blocks[base/64].mask, base + 64
}

func (v View) Value(number uint64) (int, uint64) {
	b := &v.blocks[number/64]
	return int(b.freq[number%64]), uint64(b.norm[number%64])
}

func Bytes(docs uint64) uint64 {
	return ((docs + 63) / 64) * uint64(unsafe.Sizeof(block{}))
}

// Load always uses an independent reader. A large value anywhere in the
// list declines the column, leaving the original iterator untouched.
func Load(ctx context.Context, docs uint64, r segment.PostingBatchReader) (View, error) {
	if err := ctx.Err(); err != nil {
		return View{}, err
	}
	v := View{blocks: make([]block, (docs+63)/64)}
	var batch [64]segment.RawPosting
	for {
		if err := ctx.Err(); err != nil {
			return View{}, err
		}
		n, err := r.NextBatch(batch[:])
		if err != nil {
			return View{}, err
		}
		if n == 0 {
			return v, nil
		}
		for _, p := range batch[:n] {
			if p.Number >= docs || p.Frequency < 1 || p.Frequency > math.MaxUint8 || p.Norm > math.MaxUint16 {
				return View{}, nil
			}
			b, j := &v.blocks[p.Number/64], p.Number%64
			b.mask |= uint64(1) << j
			b.freq[j], b.norm[j] = uint8(p.Frequency), uint16(p.Norm)
		}
	}
}
