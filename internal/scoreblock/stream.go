// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package scoreblock

import (
	"math"
	"math/bits"

	"github.com/RoaringBitmap/roaring/v2"
)

// A Source is borrowed by one terminal scoring pass. It may reset its own
// frequency decoder but must not advance or replace the document bitmaps.
type Source interface {
	ReadScores(chunk int, reset bool, skip int, all uint64, freq *[64]int, norm *[64]uint64) error
}

type span struct {
	start, end, chunkSize uint64
	source                Source
}

// Stream is scratch space owned by one term of one dense search. The
// masks use global document numbers. Spans retain segment-local chunk sizes.
// Release drops every reference to the snapshot before pooling this space.
type Stream struct {
	spans     []span
	all, live []uint64
	current   int
	last      uint64
}

func (s *Stream) Release() {
	clear(s.spans)
	s.spans = s.spans[:0]
	s.current = 0
	s.last = 0
	s.all = s.all[:0]
	s.live = s.live[:0]
}

func (s *Stream) Valid() bool { return len(s.spans) > 0 }

func zeros(words []uint64, n int) []uint64 {
	if cap(words) < n {
		return make([]uint64, n)
	}
	words = words[:n]
	clear(words)
	return words
}

func (s *Stream) Init(docs uint64) {
	s.Release()
	s.all = zeros(s.all, int((docs+63)/64))
}

func (s *Stream) Add(from, to, size uint64, all, live *roaring.Bitmap, r Source) {
	// Only allocate the second bitmap if some segment actually filters rows.
	if all != live && len(s.live) == 0 {
		s.live = zeros(s.live, len(s.all))
		copy(s.live, s.all[:(from+63)/64])
	}
	insert(s.all, from, all)
	if len(s.live) > 0 {
		insert(s.live, from, live)
	}
	s.spans = append(s.spans, span{from, to, size, r})
}

// Offsets between adjacent segments need not be multiples of 64.
func insert(dst []uint64, from uint64, bm *roaring.Bitmap) {
	n := bm.DenseSize()
	if n == 0 {
		return
	}
	dst = dst[from/64:]
	offset := from % 64
	prefix := dst[0]
	dst[0] = 0
	bm.WriteDenseTo(dst[:n])
	if offset != 0 {
		if n < uint64(len(dst)) {
			dst[n] = dst[n-1] >> (64 - offset)
		}
		for j := n - 1; j > 0; j-- {
			dst[j] = dst[j]<<offset | dst[j-1]>>(64-offset)
		}
		dst[0] = dst[0]<<offset | prefix
	}
}

func (s *Stream) Mask(base uint64) (uint64, uint64) {
	j := base / 64
	if j >= uint64(len(s.all)) {
		return 0, math.MaxUint64
	}
	if len(s.live) > 0 {
		return s.live[j], base + 64
	}
	return s.all[j], base + 64
}

func (s *Stream) count(lo, hi uint64) int {
	n := 0
	for lo < hi {
		end := min(hi, (lo|63)+1)
		n += bits.OnesCount64(s.all[lo/64] >> (lo % 64) & (uint64(1)<<(end-lo) - 1))
		lo = end
	}
	return n
}

// Read is called once per selected word, in ascending order. A word may
// straddle several segments or chunks. Count skipped rows in the raw mask,
// including deletions. On a new chunk seek only within its own prefix.
func (s *Stream) Read(base, keep uint64, freq *[64]int, norm *[64]uint64) error {
	for keep != 0 {
		first := base + uint64(bits.TrailingZeros64(keep))
		for first >= s.spans[s.current].end {
			s.current++
		}
		part := &s.spans[s.current]
		chunk := (first - part.start) / part.chunkSize
		start := part.start + chunk*part.chunkSize
		end := min(start+part.chunkSize, part.end, base+64)
		lo := max(base, start)
		window := (uint64(1)<<(end-base) - 1) & (math.MaxUint64 << (lo - base))
		skip := s.count(max(start, s.last), lo)
		if err := part.source.ReadScores(int(chunk), s.last <= start, skip, s.all[base/64]&window, freq, norm); err != nil {
			return err
		}
		s.last = end
		keep &^= window
	}
	return nil
}
