// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package zap

import (
	"encoding/binary"
	"testing"

	"github.com/fy0/bluge/segment"
)

// Compare with the scalar reader at every possible end of an unaligned
// input. A short read must leave the first unsupported record untouched.
func TestBatchFastPrefix(t *testing.T) {
	var numbers [64]uint32
	for j := range numbers {
		numbers[j] = 0xf1234567 + uint32(j)*23465
	}
	check := func(src []byte) {
		t.Helper()
		r := &memUvarintReader{S: src, C: 1}
		ref := *r
		scalar := PostingsIterator{freqNormReader: &chunkedIntDecoder{r: &ref}}
		var dst [66]segment.RawPosting
		rows := dst[1 : len(dst)-1]
		n := decodeBatch(r, numbers[:], rows)
		if n < 0 || n > len(rows) {
			t.Fatalf("invalid decoded row count %d", n)
		}
		if dst[0] != (segment.RawPosting{}) || dst[n+1] != (segment.RawPosting{}) {
			t.Fatal("wrote outside the decoded prefix")
		}
		for j, got := range rows[:n] {
			f, norm, _, err := scalar.readFreqNormHasLocs()
			want := segment.RawPosting{Number: uint64(numbers[j]), Frequency: int(f), Norm: norm}
			if err != nil || f == 0 || got != want {
				t.Fatalf("row %d got %+v, want %+v, err %v", j, got, want, err)
			}
		}
		if r.C != ref.C {
			t.Fatalf("after %d rows got byte %d, want %d", n, r.C, ref.C)
		}
		if n < len(numbers) {
			f, nf := binary.Uvarint(src[ref.C:])
			if nf > 0 && nf <= 2 && f >= 2 {
				_, nn := binary.Uvarint(src[ref.C+nf:])
				if nn > 0 && nn <= 3 {
					t.Fatalf("stopped early at byte %d", ref.C)
				}
			}
		}
	}
	for width := 1; width <= 3; width++ {
		src := []byte{0}
		var offsets [64]int
		for j := range numbers {
			offsets[j] = len(src)
			f, norm := uint64(2+j%126), uint64(j*13%128)
			switch width {
			case 2:
				norm += 16256
			case 3:
				f += 16256
				norm += 2097024
			}
			src = binary.AppendUvarint(src, f)
			src = binary.AppendUvarint(src, norm)
		}
		for size := 1; size <= len(src); size++ {
			check(src[:size:size])
		}
		for _, offset := range offsets {
			for _, bad := range [][]byte{{0}, {1}, {128, 0}, {129, 128, 1}, {3, 128, 128, 128, 1}} {
				altered := append([]byte(nil), src...)
				copy(altered[offset:], bad)
				check(altered)
			}
		}
	}
}
