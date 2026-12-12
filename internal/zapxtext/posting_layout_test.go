// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package zap

import (
	"bytes"
	"encoding/binary"
	"math"
	"math/bits"
	"math/rand/v2"
	"os"
	"slices"
	"testing"

	"github.com/fy0/bluge/segment"
)

// Prototype only. Replace Roaring and the frequency stream with 64-document
// masks and one fixed-width record per set bit. Keep the v3 compression and
// chunk directory, at a fixed 1,024 document numbers per chunk. A selector
// already computed by another clause can avoid reading unneeded records.
const layoutChunk = 1024
const layoutExceptions byte = 0

type layoutRecord struct {
	freqLoc uint64
	norm    uint32
}

func (r layoutRecord) width() byte {
	switch {
	case r.freqLoc <= 255 && r.norm <= 255:
		return 2
	case r.freqLoc <= 255 && r.norm <= 65535:
		return 3
	case r.freqLoc < 1<<12 && r.norm < 1<<20:
		return 4
	default:
		return 12
	}
}

func (r layoutRecord) encode(dst []byte, width byte) []byte {
	switch width {
	case 2:
		return append(dst, byte(r.freqLoc), byte(r.norm))
	case 3:
		return binary.LittleEndian.AppendUint16(append(dst, byte(r.freqLoc)), uint16(r.norm))
	case 4:
		return binary.LittleEndian.AppendUint32(dst, uint32(r.freqLoc)|r.norm<<12)
	default:
		return binary.LittleEndian.AppendUint32(binary.LittleEndian.AppendUint64(dst, r.freqLoc), r.norm)
	}
}

func readLayoutRecord(src []byte, width byte) layoutRecord {
	switch width {
	case 2:
		return layoutRecord{uint64(src[0]), uint32(src[1])}
	case 3:
		return layoutRecord{uint64(src[0]), uint32(binary.LittleEndian.Uint16(src[1:]))}
	case 4:
		u := binary.LittleEndian.Uint32(src)
		return layoutRecord{uint64(u & 4095), u >> 12}
	default:
		return layoutRecord{binary.LittleEndian.Uint64(src), binary.LittleEndian.Uint32(src[8:])}
	}
}

// A compact alternative to promoting a whole window to 3 or 4 bytes.
// The low 4 bits of the frequency/flag and 12 bits of the length fit in
// two bytes. Exceptions use another 8 + 8 bits and a bitmap of row ranks.
func encodeLayoutRows(dst []byte, rows []layoutRecord, width byte, patch bool) []byte {
	if patch && width > 2 && width <= 4 {
		var overflow uint64
		for i, row := range rows {
			if row.freqLoc >= 16 || row.norm >= 4096 {
				overflow |= 1 << i
			}
		}
		if 8+2*(len(rows)+bits.OnesCount64(overflow)) < len(rows)*int(width) {
			dst = binary.LittleEndian.AppendUint64(append(dst, layoutExceptions), overflow)
			for _, row := range rows {
				dst = binary.LittleEndian.AppendUint16(dst, uint16(row.freqLoc&15)|uint16(row.norm<<4))
			}
			for ; overflow != 0; overflow &= overflow - 1 {
				row := rows[bits.TrailingZeros64(overflow)]
				dst = append(dst, byte(row.freqLoc>>4), byte(row.norm>>12))
			}
			return dst
		}
	}
	dst = append(dst, width)
	for _, row := range rows {
		dst = row.encode(dst, width)
	}
	return dst
}

func readLayoutException(src []byte, overflow uint64, count, rank int) layoutRecord {
	u := binary.LittleEndian.Uint16(src[rank*2:])
	r := layoutRecord{uint64(u & 15), uint32(u >> 4)}
	bit := uint64(1) << rank
	if overflow&bit != 0 {
		pos := 2 * (count + bits.OnesCount64(overflow&(bit-1)))
		r.freqLoc |= uint64(src[pos]) << 4
		r.norm |= uint32(src[pos+1]) << 12
	}
	return r
}

// Transcode the actual test postings before applying any deletions. The
// fixture contains has-locations flags but no location stream in either layout.
func buildLayout(t testing.TB, p *PostingsList, patch bool) []byte {
	t.Helper()
	coder := newChunkedIntCoder(layoutChunk, p.sb.numDocs-1)
	it := p.iterator(true, true, false, nil)
	ids := p.postings.Iterator()
	var data []byte
	for base := uint64(0); base < p.sb.numDocs; base += 64 {
		var mask uint64
		var rows [64]layoutRecord
		var width byte
		n := 0
		for ids.HasNext() && uint64(ids.PeekNext()) < base+64 {
			id := ids.Next()
			chunk := id / p.chunkSize
			if chunk != it.currChunk || it.freqNormReader.isNil() {
				if err := it.loadChunk(int(chunk)); err != nil {
					t.Fatal(err)
				}
			}
			f, norm, hasLocs, err := it.readFreqNormHasLocs()
			if err != nil || f == 0 || norm > math.MaxUint32 {
				t.Fatalf("invalid fixture at %d: %d %d %v", id, f, norm, err)
			}
			mask |= 1 << (id % 64)
			rows[n] = layoutRecord{encodeFreqHasLocs(f, hasLocs), uint32(norm)}
			width = max(width, rows[n].width())
			n++
		}
		data = binary.LittleEndian.AppendUint64(data[:0], mask)
		if mask != 0 {
			data = encodeLayoutRows(data, rows[:n], width, patch)
			for j, row := range rows[:n] {
				var decoded layoutRecord
				if data[8] == layoutExceptions {
					decoded = readLayoutException(data[17:], binary.LittleEndian.Uint64(data[9:]), n, j)
				} else {
					decoded = readLayoutRecord(data[9+j*int(width):], width)
				}
				if decoded != row {
					t.Fatalf("lost frequency, location flag or norm at base %d", base)
				}
			}
		}
		if err := coder.AddBytes(base, data); err != nil {
			t.Fatal(err)
		}
	}
	coder.Close()
	var encoded bytes.Buffer
	encoded.WriteByte(0) // reserved in both layouts
	if _, err := coder.Write(&encoded); err != nil {
		t.Fatal(err)
	}
	return encoded.Bytes()
}

// Verify the full ordered stream against scalar Next outside the timed loop.
// In both timed paths consume every retained document number, frequency and
// length. No heap, BM25, searcher, selector generation or index writes here.
type layoutOutput struct {
	count int
	sum   uint64
	check []segment.RawPosting
}

func (o *layoutOutput) add(r segment.RawPosting) {
	if o.check != nil {
		o.check = append(o.check, r)
	}
	o.count++
	o.sum += r.Number + uint64(r.Frequency) + r.Norm
}

type layoutScan struct {
	p       *PostingsList
	filter  []uint64
	encoded []byte
	decoder *chunkedIntDecoder
	it      *PostingsIterator
	batch   [64]segment.RawPosting
}

func (s *layoutScan) v3(t testing.TB, out *layoutOutput) {
	s.it = s.p.iterator(true, true, false, s.it)
	for {
		n, err := s.it.NextBatch(s.batch[:])
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			return
		}
		for _, r := range s.batch[:n] {
			if s.filter == nil || s.filter[r.Number/64]&(1<<(r.Number%64)) != 0 {
				out.add(r)
			}
		}
	}
}

func (s *layoutScan) window(t testing.TB, out *layoutOutput) {
	var err error
	s.decoder, err = newChunkedIntDecoder(s.encoded, 1, s.decoder)
	if err != nil {
		t.Fatal(err)
	}
	var deleted []uint64
	if s.p.except != nil {
		// Include the cost of constructing the deletion masks on each scan.
		deleted = make([]uint64, (s.p.sb.numDocs+63)/64)
		for it := s.p.except.Iterator(); it.HasNext(); {
			d := it.Next()
			deleted[d/64] |= 1 << (d % 64)
		}
	}
	for j := range s.decoder.chunkOffsets {
		if err := s.decoder.loadChunk(j); err != nil {
			t.Fatal(err)
		}
		data := s.decoder.curChunkBytes
		for base := uint64(j * layoutChunk); len(data) > 0; base += 64 {
			present := binary.LittleEndian.Uint64(data)
			data = data[8:]
			if present == 0 {
				continue
			}
			width := data[0]
			payload := data[1:]
			keep := present
			if s.filter != nil {
				keep &= s.filter[base/64]
			}
			if deleted != nil {
				keep &^= deleted[base/64]
			}
			count := bits.OnesCount64(present)
			if width == layoutExceptions {
				overflow := binary.LittleEndian.Uint64(payload)
				payload = payload[8:]
				data = payload[2*(count+bits.OnesCount64(overflow)):]
				for ; keep != 0; keep &= keep - 1 {
					bit := bits.TrailingZeros64(keep)
					rank := bits.OnesCount64(present & ((uint64(1) << bit) - 1))
					row := readLayoutException(payload, overflow, count, rank)
					out.add(segment.RawPosting{Number: base + uint64(bit), Frequency: int(row.freqLoc >> 1), Norm: uint64(row.norm)})
				}
				continue
			}
			data = payload[count*int(width):]
			for ; keep != 0; keep &= keep - 1 {
				bit := bits.TrailingZeros64(keep)
				rank := bits.OnesCount64(present & ((uint64(1) << bit) - 1))
				row := readLayoutRecord(payload[rank*int(width):], width)
				out.add(segment.RawPosting{Number: base + uint64(bit), Frequency: int(row.freqLoc >> 1), Norm: uint64(row.norm)})
			}
		}
	}
}

func (s *layoutScan) reference(t testing.TB) layoutOutput {
	out := layoutOutput{check: make([]segment.RawPosting, 0, s.p.Count())}
	it := s.p.iterator(true, true, false, nil)
	for {
		r, err := it.Next()
		if err != nil {
			t.Fatal(err)
		}
		if r == nil {
			return out
		}
		n := r.Number()
		if s.filter == nil || s.filter[n/64]&(1<<(n%64)) != 0 {
			out.add(segment.RawPosting{Number: n, Frequency: int(r.Frequency()), Norm: r.(*Posting).NormUint64()})
		}
	}
}

func (s *layoutScan) selectEighth() {
	s.filter = make([]uint64, (s.p.sb.numDocs+63)/64)
	rng := rand.New(rand.NewPCG(9025, 711))
	for j := range s.filter {
		a, b, c := rng.Uint64(), rng.Uint64(), rng.Uint64()
		s.filter[j] = a & b & c
	}
}

var layoutProfiles = []string{"runs", "sparse", "short", "long", "mixed", "deleted"}

func TestPostingLayout(t *testing.T) {
	for _, profile := range layoutProfiles {
		s := layoutScan{p: batchTestList(t, profile)}
		for _, patch := range []bool{false, true} {
			s.encoded = buildLayout(t, s.p, patch)
			s.filter = nil
			for range 2 {
				ref := s.reference(t)
				got := layoutOutput{check: make([]segment.RawPosting, 0, ref.count)}
				s.window(t, &got)
				if !slices.Equal(got.check, ref.check) {
					t.Fatalf("%s: different ordered stream", profile)
				}
				s.selectEighth()
			}
		}
	}
	for _, r := range []layoutRecord{{254, 255}, {255, 256}, {256, 65535}, {4095, 1<<20 - 1}, {4096, 1 << 20}, {math.MaxUint64, math.MaxUint32}} {
		if readLayoutRecord(r.encode(nil, r.width()), r.width()) != r {
			t.Fatalf("record mismatch: %+v", r)
		}
	}
}

func BenchmarkPostingLayout(b *testing.B) {
	for _, profile := range layoutProfiles {
		s := layoutScan{p: batchTestList(b, profile)}
		fixed, patched := buildLayout(b, s.p, false), buildLayout(b, s.p, true)
		for _, selection := range []string{"all", "eighth"} {
			if selection == "eighth" {
				s.selectEighth()
			}
			want := s.reference(b)
			layouts := []string{"v3", "window"}
			if !bytes.Equal(fixed, patched) {
				layouts = append(layouts, "patched")
			}
			if os.Getenv("BLUGE_WINDOW_REVERSE") == "1" {
				slices.Reverse(layouts)
			}
			for _, layout := range layouts {
				b.Run(profile+"/"+selection+"/"+layout, func(b *testing.B) {
					read := s.v3
					size := uint64(len(s.p.sb.mem)-1) + s.p.postings.GetSerializedSizeInBytes()
					if layout != "v3" {
						s.encoded = fixed
						if layout == "patched" {
							s.encoded = patched
						}
						read = s.window
						size = uint64(len(s.encoded) - 1)
					}
					warm := layoutOutput{check: make([]segment.RawPosting, 0, want.count)}
					read(b, &warm)
					if !slices.Equal(warm.check, want.check) {
						b.Fatal("different ordered stream")
					}
					var out layoutOutput
					b.ReportAllocs()
					b.ResetTimer()
					for range b.N {
						out = layoutOutput{}
						read(b, &out)
						if out.sum != want.sum || out.count != want.count {
							b.Fatal("incorrect scan")
						}
					}
					b.StopTimer()
					b.ReportMetric(float64(size), "encoded-B")
					b.ReportMetric(float64(s.p.postings.GetCardinality()), "postings")
					b.ReportMetric(float64(want.count), "returned")
				})
			}
		}
	}
}
