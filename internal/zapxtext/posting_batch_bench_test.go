// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package zap

import (
	"bytes"
	"math/rand/v2"
	"testing"

	"github.com/RoaringBitmap/roaring/v2"

	"github.com/fy0/bluge/segment"
)

// Exercise the actual bitmap containers, chunk boundaries, Snappy choice,
// and variable-width frequency and norm streams without timing indexing.
func batchTestList(t testing.TB, profile string) *PostingsList {
	t.Helper()
	const docs = 196691
	random := rand.New(rand.NewPCG(43715, 713))
	bm := roaring.New()
	var deleted *roaring.Bitmap
	if profile == "deleted" {
		deleted = roaring.New()
	}
	for i := uint32(0); i < docs; i++ {
		hit := false
		switch profile {
		case "runs":
			hit = i < 65536 || i%2048 < 1536
		case "sparse":
			hit = random.IntN(100) < 2
		case "mixed":
			hit = i < 65536 && random.IntN(100) < 2 || i >= 65536 && random.IntN(100) < 38
		case "short", "long", "deleted":
			hit = random.IntN(100) < 43
		default:
			t.Fatalf("unknown profile %q", profile)
		}
		if hit {
			bm.Add(i)
		}
		if deleted != nil && random.IntN(100) < 5 {
			deleted.Add(i)
		}
	}
	bm.RunOptimize()
	size, err := getChunkSize(DefaultChunkMode, bm.GetCardinality(), docs)
	if err != nil {
		t.Fatal(err)
	}
	coder := newChunkedIntCoder(size, docs-1)
	for it := bm.Iterator(); it.HasNext(); {
		num := it.Next()
		f, n := uint64(random.IntN(6)+1), uint64(random.IntN(96)+8)
		switch profile {
		case "runs":
			f, n = 1, 12
		case "long":
			n = 128 + uint64(random.IntN(8192))
		case "mixed":
			if num%7 == 0 {
				f += 128
			}
			if num%17 == 0 {
				n += 65536
			}
			if num%3 == 0 {
				n += 256
			}
		}
		if err := coder.Add(uint64(num), encodeFreqHasLocs(f, num%2 == 0), n); err != nil {
			t.Fatal(err)
		}
	}
	coder.Close()
	var data bytes.Buffer
	data.WriteByte(0)
	if _, err := coder.Write(&data); err != nil {
		t.Fatal(err)
	}
	return &PostingsList{sb: &SegmentBase{numDocs: docs, mem: data.Bytes()}, postings: bm, except: deleted, freqOffset: 1, chunkSize: uint32(size)}
}

func BenchmarkPostingsNextBatch(b *testing.B) {
	for _, profile := range []string{"runs", "sparse", "short", "long", "mixed", "deleted"} {
		b.Run(profile, func(b *testing.B) {
			p := batchTestList(b, profile)
			var dst [64]segment.RawPosting
			var it *PostingsIterator
			scan := func() int {
				it = p.iterator(true, true, false, it)
				first, err := it.Advance(256)
				if err != nil || first == nil {
					b.Fatal(err)
				}
				count := 0
				for {
					n, err := it.NextBatch(dst[:])
					if err != nil {
						b.Fatal(err)
					}
					if n == 0 {
						return count
					}
					count += n
				}
			}
			want := scan()
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if got := scan(); got != want {
					b.Fatalf("got %d postings, want %d", got, want)
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(want), "postings/op")
		})
	}
}
