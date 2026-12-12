// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

// Package idblock compares immutable ID DocValues without exposing the
// cached bytes to readers. All row numbers here are relative to one chunk.
package idblock

import "bytes"

const group = 64

type extrema struct{ low, high uint16 }

// Block indexes up to 1024 single-valued rows in an existing decoded chunk.
// Offsets and data remain owned by the segment for the block's lifetime.
type Block struct {
	data      []byte
	offsets   []uint16
	bounds    [1024 / group]extrema
	direction int
}

// Init declines the entire chunk on ambiguous or missing values. The normal
// field source retains its multi-value and missing-value policies.
func (b *Block) Init(data []byte, offsets []uint16, separator byte) bool {
	if len(offsets) < 2 || len(offsets)-1 > len(b.bounds)*group {
		return false
	}
	for j, start := range offsets[:len(offsets)-1] {
		end := offsets[j+1]
		if int(end) <= int(start)+1 || int(end) > len(data) || data[end-1] != separator ||
			bytes.IndexByte(data[start:end-1], separator) >= 0 {
			return false
		}
	}
	b.offsets, b.data = offsets, data
	for j := range offsets[:len(offsets)-1] {
		if j == 1 || j > 1 && b.direction != 0 {
			cmp := bytes.Compare(b.value(uint16(j)), b.value(uint16(j-1)))
			if j == 1 {
				b.direction = cmp
			} else if cmp != b.direction {
				b.direction = 0
			}
		}
		e := &b.bounds[j/group]
		if j%group == 0 {
			e.low, e.high = uint16(j), uint16(j)
			continue
		}
		value := b.value(uint16(j))
		if bytes.Compare(value, b.value(e.low)) < 0 {
			e.low = uint16(j)
		} else if bytes.Compare(value, b.value(e.high)) > 0 {
			e.high = uint16(j)
		}
	}
	return true
}

func (b *Block) value(row uint16) []byte {
	return b.data[b.offsets[row] : b.offsets[row+1]-1]
}

// View exposes comparisons and copies but never a mutable chunk.
type View struct{ block *Block }

func (b *Block) View() View { return View{b} }
func (v View) Valid() bool  { return v.block != nil }

// Improving requires strict monotonicity. A duplicate can lose a tie on
// natural document order even when two adjacent IDs compare equal.
func (v View) Improving(desc bool) bool {
	if desc {
		return v.block.direction > 0
	}
	return v.block.direction < 0
}

func (v View) Compare(row uint16, key []byte) int {
	b := v.block
	return bytes.Compare(b.value(row), key)
}

// Copy never aliases the shared segment data.
func (v View) Copy(row uint16, dst []byte) []byte {
	return append(dst[:0], v.block.value(row)...)
}

// CanBeat considers whole groups, including non-matches and deleted rows.
// Overestimating the possible winners is safe. The range is inclusive.
func (v View) CanBeat(first, last uint16, key []byte, desc bool) bool {
	for j := first / group; j <= last/group; j++ {
		e := v.block.bounds[j]
		if desc {
			if v.Compare(e.high, key) >= 0 {
				return true
			}
		} else if v.Compare(e.low, key) <= 0 {
			return true
		}
	}
	return false
}
