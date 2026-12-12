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

func TestBatchMatchesScalar(t *testing.T) {
	var reuse *PostingsIterator
	for _, profile := range []string{"runs", "sparse", "short", "long", "mixed", "deleted"} {
		t.Run(profile, func(t *testing.T) {
			p := batchTestList(t, profile)
			for _, start := range []uint64{0, 265, 68631} {
				it := p.iterator(true, true, false, reuse)
				reuse = it
				scalar := p.iterator(true, true, false, nil)
				if start > 0 {
					_, err := it.Advance(start)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := scalar.Advance(start); err != nil {
						t.Fatal(err)
					}
				}
				var batch [149]segment.RawPosting
				for j := 0; ; j++ {
					size := []int{64, 1, 9, 64, 143, 63, 37}[j%7]
					n, err := it.NextBatch(batch[:size])
					if err != nil {
						t.Fatal(err)
					}
					for _, got := range batch[:n] {
						want, err := scalar.Next()
						if err != nil || want == nil || got.Number != want.Number() || got.Frequency != int(want.Frequency()) || got.Norm != want.(*Posting).NormUint64() {
							t.Fatalf("batch %d got %+v, want %+v, err=%v", j, got, want, err)
						}
					}
					if n == 0 {
						if next, err := scalar.Next(); next != nil || err != nil {
							t.Fatalf("early EOF: next=%v, err=%v", next, err)
						}
						break
					}
					if start > 0 && j%19 == 15 {
						target := batch[n-1].Number + 13
						for _, next := range []uint64{target, 0} {
							got, err := it.Advance(next)
							want, err2 := scalar.Advance(next)
							if err != nil || err2 != nil || (got == nil) != (want == nil) || got != nil && (got.Number() != want.Number() || got.Frequency() != want.Frequency() || got.(*Posting).NormUint64() != want.(*Posting).NormUint64()) {
								t.Fatalf("seek %d got %v (%v), want %v (%v)", next, got, err, want, err2)
							}
						}
					}
				}
			}
		})
	}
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

func TestBatchDeletionBoundaries(t *testing.T) {
	p := batchTestList(t, "runs")
	p.except = roaring.New()
	// Include the first chunk, the first and last documents of consecutive
	// chunks, and a tail with no live documents.
	size := uint64(p.chunkSize)
	p.except.AddRange(0, size)
	p.except.AddRange(size*2-1, size*2+1)
	p.except.AddRange(size*3-1, size*3+1)
	p.except.AddRange(184000, p.sb.numDocs)
	it := p.iterator(true, true, false, nil)
	var dst [128]segment.RawPosting
	if n, err := it.NextBatch(nil); n != 0 || err != nil || it.batchActive {
		t.Fatalf("empty read moved cursor: %d, %v", n, err)
	}
	var seen uint64
	for {
		n, err := it.NextBatch(dst[:])
		if err != nil || !it.batchActive {
			t.Fatalf("unexpected batch fallback: %v", err)
		}
		for _, d := range dst[:n] {
			if p.except.Contains(uint32(d.Number)) || d.Frequency != 1 || d.Norm != 12 {
				t.Fatalf("invalid live posting %+v", d)
			}
		}
		seen += uint64(n)
		if n == 0 {
			break
		}
	}
	if seen != p.Count() {
		t.Fatalf("got %d, want %d", seen, p.Count())
	}
	if hit, err := it.Next(); err != nil || hit != nil {
		t.Fatalf("scalar not exhausted: %v, %v", hit, err)
	}

	// Reusing the same iterator for a conjunction must respect the replacement
	// bitmap even when the original list already had a deletion mask.
	it = p.iterator(true, true, false, it)
	it.ReplaceActual(roaring.BitmapOf(uint32(size+4), uint32(size+10)))
	n, err := it.NextBatch(dst[:])
	if err != nil || it.batchActive || n != 2 || dst[0].Number != size+4 || dst[1].Number != size+10 {
		t.Fatalf("intersection: %d %v (%v)", n, dst[:n], err)
	}
}

func TestBatchDecodeError(t *testing.T) {
	p := batchTestList(t, "short")
	it := p.iterator(true, true, false, nil)
	first, err := it.Next()
	if err != nil || first == nil {
		t.Fatal("missing first hit")
	}
	// The active stream has one complete entry followed by a truncated norm.
	r := it.freqNormReader.r
	r.Reset([]byte{2, 10, 2, 128})
	var dst [64]segment.RawPosting
	n, err := it.NextBatch(dst[:])
	if n != 1 || err == nil || dst[0].Frequency != 1 || dst[0].Norm != 10 || it.batchActive {
		t.Fatalf("read %d, err=%v, first=%+v", n, err, dst[0])
	}
	// The underlying iterator may have looked ahead by up to 64 positions, but
	// only the two entries through the error should have moved its scalar cursor.
	if rank := p.postings.Rank(it.Actual.PeekNext()); rank != 4 {
		t.Fatalf("next rank = %d, want 4", rank)
	}
}
