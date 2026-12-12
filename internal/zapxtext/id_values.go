// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package zap

import (
	"bytes"
	"math"
	"sync"
	"sync/atomic"
	"unsafe"

	index "github.com/blevesearch/bleve_index_api"
	"github.com/golang/snappy"
)

// Sort candidates tend to touch many different chunks, often only once per
// query. Share decoded ID rows by immutable segment and local document number.
// Deletions change the live set, never the positions of rows within a segment.
const maxIDCacheBytes = 64 << 20

type idValueCache struct {
	bytes  atomic.Int64
	blocks []idValueBlock
}

type idValueBlock struct {
	once    sync.Once
	offsets []uint16
	data    []byte
	err     error
}

func newIDValueCache(docs uint64, blocks int) *idValueCache {
	size := int64(blocks) * int64(unsafe.Sizeof(idValueBlock{}))
	if uint64(blocks) != (docs+docValueChunkSize-1)/docValueChunkSize || size >= maxIDCacheBytes {
		return nil
	}
	c := &idValueCache{blocks: make([]idValueBlock, blocks)}
	c.bytes.Store(size)
	return c
}

func (c *idValueCache) visit(sb *SegmentBase, reader *docValueReader, state *docVisitState,
	num uint64, visitor index.DocValueVisitor) (bool, error) {
	chunk := num / docValueChunkSize
	b := &c.blocks[chunk]
	state.bytesRead = 0
	b.once.Do(func() {
		before := reader.bytesRead
		b.err = c.load(b, sb, reader, chunk)
		state.bytesRead = reader.bytesRead - before
	})
	if b.err != nil || b.offsets == nil {
		return false, b.err
	}
	row := num % docValueChunkSize
	start, end := b.offsets[row], b.offsets[row+1]
	if start != end {
		// Visitors can retain or modify values. Never expose shared bytes.
		visitValues(reader.field, bytes.Clone(b.data[start:end]), visitor)
	}
	return true, nil
}

func (c *idValueCache) load(b *idValueBlock, sb *SegmentBase, reader *docValueReader, chunk uint64) error {
	if c.bytes.Load() >= maxIDCacheBytes {
		return nil
	}
	if err := reader.loadDvChunk(chunk, sb); err != nil {
		return err
	}
	base := chunk * docValueChunkSize
	rows := min(docValueChunkSize, sb.numDocs-base)
	var length int
	if len(reader.curChunkHeader) > 0 {
		var err error
		length, err = snappy.DecodedLen(reader.curChunkData)
		if err != nil {
			return err
		}
	}
	// Oversized IDs and segments that have exhausted their allowance keep
	// using the regular per-query decoder. No truncation or format changes.
	size := int64(length) + int64(rows+1)*2
	if length > math.MaxUint16 {
		return nil
	}
	if c.bytes.Add(size) > maxIDCacheBytes {
		c.bytes.Add(-size)
		return nil
	}
	offsets := make([]uint16, rows+1)
	var row uint64
	for _, entry := range reader.curChunkHeader {
		if entry.DocNum < base+row || entry.DocNum >= base+rows || entry.DocDvOffset > uint64(length) {
			c.bytes.Add(-size)
			return errDocValueOffsets
		}
		for row < entry.DocNum-base {
			offsets[row+1] = offsets[row]
			row++
		}
		offsets[row+1] = uint16(entry.DocDvOffset)
		row++
	}
	for ; row < rows; row++ {
		offsets[row+1] = offsets[row]
	}
	if length > 0 {
		data, err := decodeSnappy(nil, reader.curChunkData)
		if err != nil {
			c.bytes.Add(-size)
			return err
		}
		b.data = data
	}
	b.offsets = offsets
	return nil
}
