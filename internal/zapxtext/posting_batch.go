// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package zap

import (
	"fmt"
	"math"

	"github.com/RoaringBitmap/roaring/v2"

	"github.com/fy0/bluge/segment"
)

// Allocated lazily only for batch scans. ManyIntIterator extracts
// the set bits a machine word at a time, but has no seek operation.
type batchPostingCursor struct {
	numbers     [64]uint32
	many        roaring.ManyIntIterator
	last        uint32
	deleted     roaring.IntPeekable
	nextDeleted uint64
}

func (i *PostingsIterator) startBatch() {
	i.batchTried = true
	if i.initErr != nil || i.postings == nil || i.postings.chunkSize == 0 || !i.Actual.HasNext() || !i.all.HasNext() {
		return
	}
	// The scorer may already have consumed the first few blocks. Replay
	// at most one typical chunk of document numbers, never the scores.
	skip := i.postings.postings.Rank(i.all.PeekNext()) - 1
	count := i.postings.postings.GetCardinality()
	if skip > 1024 || skip*2 >= count || count < impactMinPostings {
		return
	}
	// Joining sorted deletion IDs is useful only for sparse deletions.
	// Otherwise use the existing live bitmap and its seeking iterator.
	if i.postings.except != nil && i.postings.except.GetCardinality() > count/2 {
		return
	}
	if i.batch == nil {
		i.batch = &batchPostingCursor{}
	}
	b := i.batch
	b.many.Initialize(i.postings.postings)
	for skip > 0 {
		n := min(skip, uint64(len(b.numbers)))
		if b.many.NextMany(b.numbers[:n]) != int(n) {
			return
		}
		skip -= n
	}
	b.nextDeleted = math.MaxUint64
	if i.ActualBM != i.postings.postings {
		b.deleted = i.postings.except.Iterator()
		b.deleted.AdvanceIfNeeded(i.all.PeekNext())
		if b.deleted.HasNext() {
			b.nextDeleted = uint64(b.deleted.Next())
		}
	}
	i.batchActive = true
}

// The frequency stream includes deleted documents. Only skip emitting a
// row after consuming its frequency and norm, even at a chunk boundary.
func (b *batchPostingCursor) removed(num uint64) bool {
	for {
		skip := b.nextDeleted == num
		if !b.deleted.HasNext() {
			b.nextDeleted = math.MaxUint64
			return skip
		}
		b.nextDeleted = uint64(b.deleted.Next())
		if b.nextDeleted > num {
			return skip
		}
	}
}

// Next, Advance and batch reads share the same frequency stream. Catch up
// the scalar document cursors once, even when the last document was deleted.
// Subsequent batches stay on the scalar path to avoid replaying the prefix.
func (i *PostingsIterator) finishBatch() {
	i.all.AdvanceIfNeeded(i.batch.last)
	if i.all.HasNext() {
		i.all.Next()
	}
	if i.postings.postings != i.ActualBM {
		i.Actual.AdvanceIfNeeded(i.batch.last)
		if i.Actual.HasNext() && i.Actual.PeekNext() == i.batch.last {
			i.Actual.Next()
		}
	}
	i.batchActive = false
}

func (b *batchPostingCursor) read(i *PostingsIterator, dst []segment.RawPosting) (int, error) {
	size := i.postings.chunkSize
	end := uint64(0)
	if !i.freqNormReader.isNil() {
		end = (uint64(i.currChunk) + 1) * uint64(size)
	}
	written := 0
	for written < len(dst) {
		n := b.many.NextMany(b.numbers[:min(len(dst)-written, len(b.numbers))])
		if n == 0 {
			break
		}
		stop := 0
		for j := 0; j < n; {
			num := b.numbers[j]
			if uint64(num) >= end {
				chunk := num / size
				if err := i.loadChunk(int(chunk)); err != nil {
					b.last = num
					i.finishBatch()
					return written, fmt.Errorf("load sequential freq-norm chunk: %v", err)
				}
				end = (uint64(chunk) + 1) * uint64(size)
			}
			// A maximal run of live rows in one chunk can be decoded
			// without checking chunk boundaries and deletions per row.
			if j >= stop {
				limit := min(end, b.nextDeleted)
				stop = n
				if uint64(b.numbers[n-1]) >= limit {
					stop = j
					for stop < n && uint64(b.numbers[stop]) < limit {
						stop++
					}
				}
				if stop > j {
					k := decodeBatch(i.freqNormReader.r, b.numbers[j:stop], dst[written:])
					written += k
					j += k
					if j == stop {
						continue
					}
					num = b.numbers[j]
				}
			}
			// Consume deletion boundaries and any exceptional tail using
			// the checked decoder without rescanning the same run.
			j++
			freq, norm, _, err := i.readFreqNormHasLocs()
			if err != nil {
				b.last = num
				i.finishBatch()
				return written, err
			}
			if uint64(num) >= b.nextDeleted && b.removed(uint64(num)) {
				continue
			}
			dst[written] = segment.RawPosting{Number: uint64(num), Frequency: int(freq), Norm: uint64(uint32(norm))}
			written++
		}
		b.last = b.numbers[n-1]
	}
	return written, nil
}
