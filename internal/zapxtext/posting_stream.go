// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package zap

import (
	"encoding/binary"
	"math/bits"

	"github.com/fy0/bluge/internal/scoreblock"
)

// AppendScoringSegment borrows the two immutable masks, without moving
// the cursors. A singleton has no frequency stream to address by chunk.
func (i *PostingsIterator) AppendScoringSegment(s *scoreblock.Stream, from, to uint64) bool {
	if i.initErr != nil || i.normBits1Hit != 0 || i.batchActive {
		return false
	}
	p := i.postings
	if p == nil || p == emptyPostingsList || p.postings == nil {
		return true
	}
	if !i.includeFreqNorm || i.includeLocs || i.ActualBM == nil || p.chunkSize == 0 || p.sb.numDocs != to-from {
		return false
	}
	s.Add(from, to, uint64(p.chunkSize), p.postings, i.ActualBM, i)
	return true
}

// ReadScores takes over the frequency cursor for the remainder of the
// search. Every set bit in all consumes one row, even for a deleted document.
// On v3 we can skip entire chunks but must parse intervening varints.
func (i *PostingsIterator) ReadScores(chunk int, reset bool, skip int, all uint64, freq *[64]int, norm *[64]uint64) error {
	if reset {
		if err := i.loadChunk(chunk); err != nil {
			return err
		}
	}
	r := i.freqNormReader.r
	left := skip + bits.OnesCount64(all)
	for left > 0 {
		if left >= 4 && (skip == 0 || skip >= 4) && r.Len() >= 8 {
			data := r.S[r.C:]
			word := binary.LittleEndian.Uint64(data)
			// All continuation bits clear, and each frequency byte >= 2.
			// A borrow from any frequency byte sets its high bit.
			if word&0x8080808080808080 == 0 && (word-0x0002000200020002)&0x0080008000800080 == 0 {
				r.C += 8
				left -= 4
				if skip > 0 {
					skip -= 4
					continue
				}
				all = storeShort(all, word, freq, norm)
				all = storeShort(all, word>>16, freq, norm)
				all = storeShort(all, word>>32, freq, norm)
				all = storeShort(all, word>>48, freq, norm)
				continue
			}
			if len(data) >= 12 && longPair(word) {
				right := binary.LittleEndian.Uint64(data[4:]) >> 16
				if longPair(right) {
					r.C += 12
					left -= 4
					if skip > 0 {
						skip -= 4
						continue
					}
					all = storeLong(all, word, freq, norm)
					all = storeLong(all, word>>24, freq, norm)
					all = storeLong(all, right, freq, norm)
					all = storeLong(all, right>>24, freq, norm)
					continue
				}
			}
		}
		f, n, _, err := i.readFreqNormHasLocs()
		if err != nil {
			return err
		}
		left--
		if skip > 0 {
			skip--
			continue
		}
		bit := bits.TrailingZeros64(all)
		freq[bit], norm[bit] = int(f), uint64(uint32(n))
		all &= all - 1
	}
	return nil
}

// Two [frequency, norm-low | 0x80, norm-high] triples in the low 48 bits.
func longPair(w uint64) bool {
	return w&0x808080808080 == 0x008000008000 && (w-0x000002000002)&0x000080000080 == 0
}

func storeShort(mask, word uint64, freq *[64]int, norm *[64]uint64) uint64 {
	bit := bits.TrailingZeros64(mask)
	freq[bit], norm[bit] = int(byte(word)>>1), uint64(byte(word>>8))
	return mask & (mask - 1)
}

func storeLong(mask, word uint64, freq *[64]int, norm *[64]uint64) uint64 {
	bit := bits.TrailingZeros64(mask)
	freq[bit], norm[bit] = int(byte(word)>>1), word>>8&127|word>>9&0x3f80
	return mask & (mask - 1)
}
