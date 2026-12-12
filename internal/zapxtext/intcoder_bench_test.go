package zap

import (
	"bytes"
	"io"
	"math/rand"
	"testing"
)

func BenchmarkChunkedIntCoder(b *testing.B) {
	random := make([]byte, 32*1024)
	_, _ = rand.New(rand.NewSource(1)).Read(random)
	for _, test := range []struct {
		name string
		data []byte
	}{
		{"small", []byte{1, 2, 3, 4}},
		{"compressible", bytes.Repeat([]byte{1, 2, 3, 4}, 128*1024)},
		{"incompressible", random},
	} {
		b.Run(test.name, func(b *testing.B) {
			const chunks = 16
			coder := newChunkedIntCoder(1, chunks-1)
			b.SetBytes(int64(chunks * len(test.data)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				coder.Reset()
				for chunk := uint64(0); chunk < chunks; chunk++ {
					if err := coder.AddBytes(chunk, test.data); err != nil {
						b.Fatal(err)
					}
				}
				coder.Close()
				if _, err := coder.Write(io.Discard); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkFreqNormLayout isolates decoding a full block. The byte planes
// are a prototype for blocks whose values fit, never an on-disk format.
// Use identical chunk framing and the same adaptive Snappy policy.
func BenchmarkFreqNormLayout(b *testing.B) {
	const count = 1024
	type input struct {
		freq, norm uint64
		locs       bool
	}
	for _, profile := range []string{"periodic", "short", "long"} {
		rng := rand.New(rand.NewSource(20261212))
		var want [count]input
		for j := range want {
			switch profile {
			case "periodic":
				i := 2 * j
				want[j] = input{uint64(1 + i%7), uint64(2 + i%7 + i%13), false}
			case "short":
				want[j] = input{uint64(1 + rng.Intn(8)), uint64(8 + rng.Intn(120)), j%3 == 0}
			case "long":
				want[j] = input{uint64(1 + rng.Intn(16)), uint64(128 + rng.Intn(1920)), j%3 == 0}
			}
		}
		for _, layout := range []string{"v3", "planes"} {
			b.Run(profile+"/"+layout, func(b *testing.B) {
				coder := newChunkedIntCoder(count, count-1)
				var planes [3 * count]byte
				wide := false
				for j, item := range want {
					f := encodeFreqHasLocs(item.freq, item.locs)
					if f > 255 || item.norm > 65535 || item.freq == 0 {
						b.Fatal("requires varint fallback")
					}
					if layout == "v3" {
						if err := coder.Add(uint64(j), f, item.norm); err != nil {
							b.Fatal(err)
						}
					} else {
						planes[j] = byte(f)
						planes[count+j] = byte(item.norm)
						planes[2*count+j] = byte(item.norm >> 8)
						wide = wide || item.norm > 255
					}
				}
				if layout == "planes" {
					n := 2 * count
					if wide {
						n += count
					}
					if err := coder.AddBytes(0, planes[:n]); err != nil {
						b.Fatal(err)
					}
				}
				coder.Close()
				var buf bytes.Buffer
				buf.WriteByte(0) // reserve offset zero for termNotEncoded
				size, err := coder.Write(&buf)
				if err != nil {
					b.Fatal(err)
				}
				decoder, err := newChunkedIntDecoder(buf.Bytes(), 1, nil)
				if err != nil {
					b.Fatal(err)
				}
				it := PostingsIterator{freqNormReader: decoder}
				var got [count]input
				decode := func() {
					if err := decoder.loadChunk(0); err != nil {
						b.Fatal(err)
					}
					if layout == "v3" {
						for j := range got {
							f, n, l, err := it.readFreqNormHasLocs()
							if err != nil {
								b.Fatal(err)
							}
							got[j] = input{f, n, l}
						}
						return
					}
					data := decoder.curChunkBytes
					if len(data) != 2*count && len(data) != 3*count {
						b.Fatal("invalid planes")
					}
					for j := range got {
						f, l := decodeFreqHasLocs(uint64(data[j]))
						n := uint64(data[count+j])
						if len(data) == 3*count {
							n |= uint64(data[2*count+j]) << 8
						}
						got[j] = input{f, n, l}
					}
				}
				decode()
				if got != want {
					b.Fatal("decode mismatch")
				}
				b.ReportAllocs()
				b.ResetTimer()
				for range b.N {
					decode()
				}
				b.StopTimer()
				b.ReportMetric(float64(size)/count, "bytes/posting")
				if got != want {
					b.Fatal("decode mismatch after reuse")
				}
			})
		}
	}
}
