// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package zap

import "github.com/fy0/bluge/segment"

// decodeBatch consumes one- or two-byte frequencies and up to three-byte
// norms. It stops before any larger, zero-frequency or incomplete record.
// The checked decoder handles the remaining varints and reports errors.
func decodeBatch(r *memUvarintReader, numbers []uint32, dst []segment.RawPosting) int {
	data := r.S
	pos := r.C
	n, consumed := unpackShort(data[pos:], numbers, dst)
	pos += consumed
	for n < len(numbers) && pos+1 < len(data) {
		f := data[pos]
		freq := int(f >> 1)
		p := pos + 1
		if f >= 128 {
			if p+1 >= len(data) || data[p] >= 128 {
				break
			}
			freq = freq&63 | int(data[p])<<6
			p++
		}
		if freq == 0 {
			break
		}
		lo := data[p]
		norm := uint64(lo)
		p++
		if lo >= 128 {
			if p >= len(data) {
				break
			}
			hi := data[p]
			norm = uint64(lo&127) | uint64(hi&127)<<7
			p++
			if hi >= 128 {
				if p >= len(data) || data[p] >= 128 {
					break
				}
				norm |= uint64(data[p]) << 14
				p++
			}
		}
		dst[n] = segment.RawPosting{Number: uint64(numbers[n]), Frequency: freq, Norm: norm}
		n++
		pos = p
	}
	r.C = pos
	return n
}
