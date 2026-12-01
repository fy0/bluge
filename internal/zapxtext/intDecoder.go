//  Copyright (c) 2019 Couchbase, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// 		http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package zap

import (
	"fmt"
)

type chunkedIntDecoder struct {
	startOffset     uint64
	dataStartOffset uint64
	chunkOffsets    []uint64
	curChunkBytes   []byte
	uncompressed    []byte
	data            []byte
	r               *memUvarintReader

	bytesRead uint64
}

func newChunkedIntDecoder(buf []byte, offset uint64, rv *chunkedIntDecoder) (*chunkedIntDecoder, error) {
	if rv == nil {
		rv = &chunkedIntDecoder{r: newMemUvarintReader(nil)}
	}
	rv.startOffset = offset
	rv.data = buf

	if offset == termNotEncoded {
		return rv, nil
	}
	if offset >= uint64(len(buf)) {
		return rv, fmt.Errorf("integer stream offset %d out of bounds", offset)
	}
	reader := newMemUvarintReader(buf[offset:])
	numChunks, err := reader.ReadUvarint()
	if err != nil || numChunks > uint64(reader.Len()) {
		return rv, fmt.Errorf("invalid integer chunk count")
	}

	if uint64(cap(rv.chunkOffsets)) >= numChunks {
		rv.chunkOffsets = rv.chunkOffsets[:numChunks]
	} else {
		rv.chunkOffsets = make([]uint64, numChunks)
	}
	var previous uint64
	for i := range rv.chunkOffsets {
		end, err := reader.ReadUvarint()
		if err != nil || end < previous || end > uint64(reader.Len()) {
			return rv, fmt.Errorf("invalid integer chunk offset")
		}
		rv.chunkOffsets[i] = end
		previous = end
	}
	rv.bytesRead += uint64(reader.C)
	rv.dataStartOffset = offset + uint64(reader.C)
	return rv, nil
}

func (d *chunkedIntDecoder) getBytesRead() uint64 {
	return d.bytesRead
}

func (d *chunkedIntDecoder) loadChunk(chunk int) error {
	if d.startOffset == termNotEncoded {
		d.curChunkBytes = nil
		d.r.Reset(nil)
		return nil
	}

	if chunk < 0 || chunk >= len(d.chunkOffsets) {
		return fmt.Errorf("tried to load freq chunk that doesn't exist %d/(%d)",
			chunk, len(d.chunkOffsets))
	}

	start, end := readChunkBoundary(chunk, d.chunkOffsets)
	if start > end || d.dataStartOffset > uint64(len(d.data)) || end > uint64(len(d.data))-d.dataStartOffset {
		return fmt.Errorf("integer chunk %d out of bounds", chunk)
	}

	var err error
	encoded := d.data[d.dataStartOffset+start : d.dataStartOffset+end]
	if len(encoded) == 0 {
		d.curChunkBytes = nil
		d.r.Reset(nil)
		return nil
	}
	switch encoded[0] {
	case intChunkRaw:
		d.curChunkBytes = encoded[1:]
	case intChunkSnappy:
		d.curChunkBytes, err = decodeSnappy(d.uncompressed[:cap(d.uncompressed)], encoded[1:])
		if err != nil {
			return fmt.Errorf("error decompressing integer chunk %d: %w", chunk, err)
		}
		d.uncompressed = d.curChunkBytes
	default:
		return fmt.Errorf("unknown integer chunk encoding %d", encoded[0])
	}
	d.bytesRead += end - start
	d.r.Reset(d.curChunkBytes)

	return nil
}

func (d *chunkedIntDecoder) reset() {
	d.startOffset = 0
	d.dataStartOffset = 0
	d.chunkOffsets = d.chunkOffsets[:0]
	d.curChunkBytes = d.curChunkBytes[:0]
	d.uncompressed = d.uncompressed[:0]
	d.bytesRead = 0
	d.data = d.data[:0]
	if d.r != nil {
		d.r.Reset([]byte(nil))
	}
}

func (d *chunkedIntDecoder) isNil() bool {
	return len(d.curChunkBytes) == 0
}

func (d *chunkedIntDecoder) readUvarint() (uint64, error) {
	return d.r.ReadUvarint()
}

func (d *chunkedIntDecoder) readBytes(start, end int) ([]byte, error) {
	if start < 0 || start > end || end > len(d.curChunkBytes) {
		return nil, fmt.Errorf("integer chunk byte range out of bounds")
	}
	return d.curChunkBytes[start:end], nil
}

func (d *chunkedIntDecoder) remainingLen() int {
	return len(d.curChunkBytes) - d.r.Len()
}
