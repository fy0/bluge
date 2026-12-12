//go:build amd64 && !purego

// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package zap

import (
	"unsafe"

	"golang.org/x/sys/cpu"

	"github.com/fy0/bluge/segment"
)

// Norms in the common v3 records occupy one or two bytes. Select a
// width for this run, then leave any exceptional rows to the Go decoder.
func unpackShort(data []byte, numbers []uint32, dst []segment.RawPosting) (int, int) {
	// Each store writes three adjacent 64-bit lanes in RawPosting order.
	var row segment.RawPosting
	if unsafe.Sizeof(row) != 24 || unsafe.Offsetof(row.Number) != 0 || unsafe.Offsetof(row.Frequency) != 8 || unsafe.Offsetof(row.Norm) != 16 {
		return 0, 0
	}
	if !cpu.X86.HasAVX2 || len(data) < 8 || len(numbers) < 4 {
		return 0, 0
	}
	width, count := 2, len(data)/2
	if data[1] >= 128 {
		// The three-byte kernel reads a full 16-byte vector for each
		// 12-byte group. Reserve the additional four bytes in bounds.
		width, count = 3, (len(data)-4)/3
	}
	count = min(count, len(numbers), len(dst)) &^ 3
	if count == 0 {
		return 0, 0
	}
	n := unpackAVX(&data[0], &numbers[0], &dst[0], count, width*4)
	return n, n * width
}

//go:noescape
func unpackAVX(src *byte, numbers *uint32, dst *segment.RawPosting, n, stride int) int
