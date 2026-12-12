//  Copyright (c) 2017 Couchbase, Inc.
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
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sort"
	"unsafe"

	index "github.com/blevesearch/bleve_index_api"
	segment "github.com/blevesearch/scorch_segment_api/v2"

	"github.com/fy0/bluge/internal/blugeidx"
)

const reflectStaticSizedocValueReader = int(unsafe.Sizeof(docValueReader{}))

var errDocValueOffsets = errors.New("docvalue offsets out of bounds")

type docNumTermsVisitor func(docNum uint64, terms []byte) error

type docVisitState struct {
	dvrs    []*docValueReader
	segment *SegmentBase

	bytesRead uint64
}

func (d *docVisitState) BytesRead() uint64 {
	return d.bytesRead
}

func (d *docVisitState) BytesWritten() uint64 {
	return 0
}

func (d *docVisitState) ResetBytesRead(val uint64) {
	d.bytesRead = val
}

type docValueReader struct {
	field          string
	curChunkNum    uint64
	chunkOffsets   []uint64
	dvDataLoc      uint64
	dvDataEnd      uint64
	curChunkHeader []MetaData
	curChunkData   []byte // compressed data cache
	uncompressed   []byte // temp buf for snappy decompression

	bytesRead uint64
}

func (di *docValueReader) size() int {
	return reflectStaticSizedocValueReader + SizeOfPtr +
		len(di.field) +
		len(di.chunkOffsets)*SizeOfUint64 +
		len(di.curChunkHeader)*reflectStaticSizeMetaData +
		len(di.curChunkData)
}

func (di *docValueReader) cloneInto(rv *docValueReader) *docValueReader {
	if rv == nil {
		rv = &docValueReader{}
	}

	rv.field = di.field
	rv.curChunkNum = math.MaxUint64
	rv.chunkOffsets = di.chunkOffsets // immutable, so it's sharable
	rv.dvDataLoc = di.dvDataLoc
	rv.dvDataEnd = di.dvDataEnd
	rv.curChunkHeader = rv.curChunkHeader[:0]
	rv.curChunkData = nil
	rv.uncompressed = rv.uncompressed[:0]

	return rv
}

func (di *docValueReader) curChunkNumber() uint64 {
	return di.curChunkNum
}

func (sb *SegmentBase) loadFieldDocValueReader(field string,
	fieldDvLocStart, fieldDvLocEnd uint64) (*docValueReader, error) {
	if fieldDvLocStart == fieldNotUninverted {
		return nil, nil
	}

	if fieldDvLocStart > fieldDvLocEnd || fieldDvLocEnd > uint64(len(sb.mem)) || fieldDvLocEnd-fieldDvLocStart <= 16 {
		return nil, fmt.Errorf("loadFieldDocValueReader: fieldDvLoc too small: %d-%d", fieldDvLocEnd, fieldDvLocStart)
	}
	offsetsEnd := fieldDvLocEnd - 16
	chunkOffsetsLen := binary.BigEndian.Uint64(sb.mem[offsetsEnd : offsetsEnd+8])
	numChunks := binary.BigEndian.Uint64(sb.mem[offsetsEnd+8 : fieldDvLocEnd])
	if chunkOffsetsLen > offsetsEnd-fieldDvLocStart || numChunks > chunkOffsetsLen {
		return nil, fmt.Errorf("invalid docvalue chunk offsets length or count")
	}
	offsetsStart := offsetsEnd - chunkOffsetsLen

	fdvIter := &docValueReader{
		curChunkNum:  math.MaxUint64,
		field:        field,
		chunkOffsets: make([]uint64, numChunks),
		dvDataLoc:    fieldDvLocStart,
		dvDataEnd:    offsetsStart,
	}

	reader := newMemUvarintReader(sb.mem[offsetsStart:offsetsEnd])
	var previous uint64
	for i := range fdvIter.chunkOffsets {
		loc, err := reader.ReadUvarint()
		if err != nil || loc < previous || loc > offsetsStart-fieldDvLocStart {
			return nil, fmt.Errorf("corrupted chunk offset during segment load")
		}
		fdvIter.chunkOffsets[i] = loc
		previous = loc
	}
	sb.incrementBytesRead(16 + uint64(reader.C))
	return fdvIter, nil
}

func (d *docValueReader) getBytesRead() uint64 {
	return d.bytesRead
}

func (d *docValueReader) incrementBytesRead(val uint64) {
	d.bytesRead += val
}

func (di *docValueReader) loadDvChunk(chunkNumber uint64, s *SegmentBase) error {
	if chunkNumber >= uint64(len(di.chunkOffsets)) {
		return fmt.Errorf("docvalue chunk %d out of bounds", chunkNumber)
	}
	start, end := readChunkBoundary(int(chunkNumber), di.chunkOffsets)
	if start > end || di.dvDataLoc > di.dvDataEnd || di.dvDataEnd > uint64(len(s.mem)) || end > di.dvDataEnd-di.dvDataLoc {
		return fmt.Errorf("docvalue chunk offsets out of bounds")
	}
	data := s.mem[di.dvDataLoc+start : di.dvDataLoc+end]
	di.curChunkNum = math.MaxUint64
	if len(data) != 0 {
		if err := di.readDvChunk(data); err != nil {
			return err
		}
	} else {
		di.curChunkHeader = di.curChunkHeader[:0]
		di.curChunkData = nil
	}
	di.incrementBytesRead(uint64(len(data)))
	di.curChunkNum = chunkNumber
	di.uncompressed = di.uncompressed[:0]
	return nil
}

func (di *docValueReader) readDvChunk(data []byte) error {
	reader := newMemUvarintReader(data)
	numDocs, err := reader.ReadUvarint()
	if err != nil || numDocs > uint64(reader.Len()/2) {
		return fmt.Errorf("invalid docvalue chunk document count")
	}
	if uint64(cap(di.curChunkHeader)) < numDocs {
		di.curChunkHeader = make([]MetaData, numDocs)
	} else {
		di.curChunkHeader = di.curChunkHeader[:numDocs]
	}
	var previousDocNum, previousOffset uint64
	for i := range di.curChunkHeader {
		docNumDelta, err := reader.ReadUvarint()
		if err != nil || docNumDelta > math.MaxUint64-previousDocNum {
			return fmt.Errorf("invalid docvalue document delta")
		}
		valueOffsetDelta, err := reader.ReadUvarint()
		if err != nil || valueOffsetDelta > math.MaxUint64-previousOffset {
			return fmt.Errorf("invalid docvalue offset delta")
		}
		previousDocNum += docNumDelta
		previousOffset += valueOffsetDelta
		di.curChunkHeader[i] = MetaData{
			DocNum:      previousDocNum,
			DocDvOffset: previousOffset,
		}
	}

	di.curChunkData = data[reader.C:]
	return nil
}

func (di *docValueReader) iterateAllDocValues(s *SegmentBase, visitor docNumTermsVisitor) error {
	for i := uint64(0); i < uint64(len(di.chunkOffsets)); i++ {
		err := di.loadDvChunk(i, s)
		if err != nil {
			return err
		}

		if len(di.curChunkHeader) == 0 {
			continue
		}
		uncompressed, err := decodeSnappy(di.uncompressed[:cap(di.uncompressed)], di.curChunkData)
		if err != nil {
			return err
		}
		di.uncompressed = uncompressed

		start := uint64(0)
		for _, entry := range di.curChunkHeader {
			if entry.DocNum >= s.numDocs {
				return fmt.Errorf("docvalue document %d out of bounds", entry.DocNum)
			}
			if start > entry.DocDvOffset || entry.DocDvOffset > uint64(len(uncompressed)) {
				return errDocValueOffsets
			}
			err = visitor(entry.DocNum, uncompressed[start:entry.DocDvOffset])
			if err != nil {
				return err
			}

			start = entry.DocDvOffset
		}
	}

	return nil
}

func (di *docValueReader) visitDocValues(docNum uint64,
	visitor index.DocValueVisitor) error {
	start, end := di.getDocValueLocs(docNum)
	if start == 0 && end == 0 {
		return nil
	}
	if len(di.uncompressed) == 0 {
		var err error
		di.uncompressed, err = decodeSnappy(di.uncompressed[:cap(di.uncompressed)], di.curChunkData)
		if err != nil {
			return err
		}
	}
	if start > end || end > uint64(len(di.uncompressed)) {
		return errDocValueOffsets
	}
	values := di.uncompressed[start:end]
	if di.field == blugeidx.IDFieldName {
		// Match the compact ID cache's ownership contract on oversized
		// chunks and on cache exhaustion. The next chunk reuses this buffer.
		values = bytes.Clone(values)
	}
	visitValues(di.field, values, visitor)
	return nil
}

func visitValues(field string, uncompressed []byte, visitor index.DocValueVisitor) {
	for {
		i := bytes.IndexByte(uncompressed, index.DocValueTermSeparator)
		if i < 0 {
			break
		}

		visitor(field, uncompressed[0:i])
		uncompressed = uncompressed[i+1:]
	}
}

func (di *docValueReader) getDocValueLocs(docNum uint64) (uint64, uint64) {
	i := sort.Search(len(di.curChunkHeader), func(i int) bool {
		return di.curChunkHeader[i].DocNum >= docNum
	})
	if i < len(di.curChunkHeader) && di.curChunkHeader[i].DocNum == docNum {
		return ReadDocValueBoundary(i, di.curChunkHeader)
	}
	return 0, 0
}

func (sb *SegmentBase) VisitDocValues(localDocNum uint64, fields []string,
	visitor index.DocValueVisitor, dvsIn segment.DocVisitState) (
	segment.DocVisitState, error) {
	if localDocNum >= sb.numDocs {
		return dvsIn, nil
	}
	dvs, ok := dvsIn.(*docVisitState)
	if !ok || dvs == nil || dvs.segment != sb {
		dvs = &docVisitState{segment: sb}
	}

	if dvs.dvrs == nil {
		dvs.dvrs = make([]*docValueReader, len(sb.fieldsInv))
	}

	var fieldIDPlus1, fieldID uint16
	var dvr, dvIter *docValueReader
	docInChunk := localDocNum / docValueChunkSize
	for _, field := range fields {
		if fieldIDPlus1, ok = sb.fieldsMap[field]; !ok {
			continue
		}
		fieldID = fieldIDPlus1 - 1

		if dvs.dvrs[fieldID] == nil {
			dvIter = sb.fieldDvReaders[SectionInvertedTextIndex][fieldID]
			if dvIter != nil {
				dvs.dvrs[fieldID] = dvIter.cloneInto(dvs.dvrs[fieldID])
			}
		}

		dvr = dvs.dvrs[fieldID]
		if dvr != nil {
			if field == blugeidx.IDFieldName && sb.idValues != nil {
				handled, err := sb.idValues.visit(sb, dvr, dvs, localDocNum, visitor)
				if err != nil {
					return dvs, err
				}
				if handled {
					continue
				}
			}
			if docInChunk != dvr.curChunkNumber() {
				err := dvr.loadDvChunk(docInChunk, sb)
				if err != nil {
					return dvs, err
				}
				dvs.ResetBytesRead(dvr.getBytesRead())
			} else {
				dvs.ResetBytesRead(0)
			}

			if err := dvr.visitDocValues(localDocNum, visitor); err != nil {
				return dvs, err
			}
		}
	}
	return dvs, nil
}

func (sb *SegmentBase) VisitableDocValueFields() ([]string, error) {
	return sb.fieldDvNames, nil
}
