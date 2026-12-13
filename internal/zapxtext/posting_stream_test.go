// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package zap

import (
	"encoding/binary"
	"math"
	"math/bits"
	"math/rand/v2"
	"testing"

	"github.com/fy0/bluge/internal/scoreblock"
)

func TestScoringStream(t *testing.T) {
	var stream scoreblock.Stream
	rng := rand.New(rand.NewPCG(934, 559))
	for _, profile := range []string{"deleted", "runs", "short", "long", "mixed", "sparse"} {
		p := batchTestList(t, profile)
		ref := (&layoutScan{p: p}).reference(t)
		for _, offset := range []uint64{0, 1, 37, 63} {
			stream.Init(offset + p.sb.numDocs)
			it := p.iterator(true, true, false, nil)
			if _, err := it.Advance(12345); err != nil {
				t.Fatal(err)
			}
			if !it.AppendScoringSegment(&stream, offset, offset+p.sb.numDocs) {
				t.Fatal("declined")
			}
			var freq [64]int
			var norm [64]uint64
			j := 0
			for base := uint64(0); ; base += 64 {
				live, next := stream.Mask(base)
				if next == math.MaxUint64 {
					break
				}
				keep := live
				if offset > 0 {
					keep &= rng.Uint64()
					if base%1024 > 256 {
						keep = 0
					}
				}
				if keep != 0 {
					if err := stream.Read(base, keep, &freq, &norm); err != nil {
						t.Fatal(err)
					}
				}
				for live != 0 {
					bit := bits.TrailingZeros64(live)
					r := ref.check[j]
					if base+uint64(bit) != offset+r.Number || keep&(1<<bit) != 0 && (freq[bit] != r.Frequency || norm[bit] != r.Norm) {
						t.Fatalf("%s offset=%d row %d: got %d/%d/%d, want %+v", profile, offset, j, base+uint64(bit)-offset, freq[bit], norm[bit], r)
					}
					live &= live - 1
					j++
				}
			}
			if j != len(ref.check) {
				t.Fatalf("%s: %d/%d", profile, j, len(ref.check))
			}
			stream.Release()
			if stream.Valid() {
				t.Fatal("retained source")
			}
		}
	}
}

func TestScoringStreamVarints(t *testing.T) {
	// Place zero frequencies (no norm), multi-byte values and truncation
	// in each lane. Adjacent values must not be consumed as part of a row.
	for _, length := range []uint64{0, 127, 128, 16383, 16384, math.MaxUint32} {
		for lane := range 8 {
			for _, exception := range []uint64{0, 1, 63, 64, 1 << 20} {
				data := make([]byte, 0, 64)
				for j := range 8 {
					f := uint64(j + 1)
					if j == lane {
						f = exception
					}
					data = binary.AppendUvarint(data, encodeFreqHasLocs(f, j%2 == 0))
					if f != 0 {
						data = binary.AppendUvarint(data, length)
					}
				}
				for _, cut := range []int{len(data), len(data) - 1} {
					it := &PostingsIterator{freqNormReader: &chunkedIntDecoder{r: newMemUvarintReader(data[:cut])}}
					var freq [64]int
					var norm [64]uint64
					err := it.ReadScores(0, false, 0, 255, &freq, &norm)
					if (err == nil) != (cut == len(data)) {
						t.Fatalf("cut=%d err=%v", cut, err)
					}
					if err != nil {
						continue
					}
					for j := range 8 {
						f, n := uint64(j+1), length
						if j == lane {
							f = exception
						}
						if f == 0 {
							n = 0
						}
						if freq[j] != int(f) || norm[j] != n {
							t.Fatalf("lane %d row %d: got %d/%d, want %d/%d", lane, j, freq[j], norm[j], f, n)
						}
					}
				}
			}
		}
	}
}
