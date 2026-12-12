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
	"fmt"
	"io"
	"math"
	"os"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/RoaringBitmap/roaring/v2"
	index "github.com/blevesearch/bleve_index_api"
	mmap "github.com/blevesearch/mmap-go"
	segment "github.com/blevesearch/scorch_segment_api/v2"
	"github.com/blevesearch/vellum"

	"github.com/fy0/bluge/internal/blugeidx"
)

const reflectStaticSizeSegmentBase = int(unsafe.Sizeof(SegmentBase{}))

func Open(path string) (*Segment, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	mm, err := mmap.Map(f, mmap.RDONLY, 0)
	if err != nil {
		_ = f.Close()
		return nil, err
	}

	sb, err := LoadBytes(mm)
	if err != nil {
		_ = mm.Unmap()
		_ = f.Close()
		return nil, err
	}
	return &Segment{
		SegmentBase: *sb,
		f:           f,
		mm:          mm,
		path:        path,
		refs:        1,
		version:     sb.version,
		crc:         sb.memCRC,
	}, nil
}

type SegmentBase struct {
	bytesRead    uint64
	bytesWritten uint64

	mem                 []byte
	memCRC              uint32
	version             uint32
	chunkMode           uint32
	fieldsMap           map[string]uint16                     // fieldName -> fieldID+1
	fieldsOptions       map[string]index.FieldIndexingOptions // fieldName -> fieldOptions
	fieldsInv           []string                              // fieldID -> fieldName
	fieldStats          []fieldStats                          // fieldID -> collection statistics
	fieldsSectionsMap   [][]uint64                            // fieldID -> section -> address
	numDocs             uint64
	storedIndexOffset   uint64
	sectionsIndexOffset uint64
	fieldDvReaders      [][]*docValueReader // naive chunk cache per field; section->fieldID->reader
	fieldDvNames        []string            // field names cached in fieldDvReaders
	idValues            *idValueCache
	size                int

	invIndexCache     *invertedIndexCache
	validatedPostings *sync.Map
}

func (sb *SegmentBase) FormatVersion() uint32 {
	return sb.version
}

func (sb *SegmentBase) Size() int {
	if sb.idValues != nil {
		return sb.size + int(sb.idValues.bytes.Load())
	}
	return sb.size
}

func (sb *SegmentBase) updateSize() {
	sizeInBytes := reflectStaticSizeSegmentBase +
		cap(sb.mem)

	for k := range sb.fieldsMap {
		sizeInBytes += (len(k) + SizeOfString) + SizeOfUint16
	}

	for k := range sb.fieldsOptions {
		sizeInBytes += (len(k) + SizeOfString) + SizeOfUint64
	}

	for _, entry := range sb.fieldsInv {
		sizeInBytes += len(entry) + SizeOfString
	}
	sizeInBytes += len(sb.fieldStats) * 2 * SizeOfUint64

	for _, secDvReaders := range sb.fieldDvReaders {
		for _, v := range secDvReaders {
			sizeInBytes += SizeOfUint16 + SizeOfPtr
			if v != nil {
				sizeInBytes += v.size()
			}
		}
	}

	sb.size = sizeInBytes
}

func (sb *SegmentBase) AddRef()             {}
func (sb *SegmentBase) DecRef() (err error) { return nil }
func (sb *SegmentBase) Close() (err error) {
	sb.invIndexCache.Clear()
	return nil
}

type Segment struct {
	SegmentBase

	f       *os.File
	mm      mmap.MMap
	path    string
	version uint32
	crc     uint32

	m    sync.Mutex // Protects the fields that follow.
	refs int64
}

func (s *Segment) Size() int {
	sizeOfUints := 16

	sizeInBytes := (len(s.path) + SizeOfString) + sizeOfUints

	sizeInBytes += 16

	return sizeInBytes + s.SegmentBase.Size() - cap(s.mem)
}

func (s *Segment) AddRef() {
	s.m.Lock()
	s.refs++
	s.m.Unlock()
}

func (s *Segment) DecRef() (err error) {
	s.m.Lock()
	s.refs--
	if s.refs == 0 {
		err = s.closeActual()
	}
	s.m.Unlock()
	return err
}

func (s *Segment) ResetBytesRead(val uint64) {
	atomic.StoreUint64(&s.bytesRead, val)
}

func (s *Segment) BytesRead() uint64 {
	return atomic.LoadUint64(&s.bytesRead)
}

func (s *Segment) BytesWritten() uint64 {
	return 0
}

func (sb *SegmentBase) BytesWritten() uint64 {
	return atomic.LoadUint64(&sb.bytesWritten)
}

func (sb *SegmentBase) setBytesWritten(val uint64) {
	atomic.AddUint64(&sb.bytesWritten, val)
}

func (sb *SegmentBase) BytesRead() uint64 {
	return 0
}

func (sb *SegmentBase) ResetBytesRead(val uint64) {}

func (sb *SegmentBase) incrementBytesRead(val uint64) {
	atomic.AddUint64(&sb.bytesRead, val)
}

func (sb *SegmentBase) loadFields() error {
	pos := sb.sectionsIndexOffset
	if pos >= uint64(len(sb.mem)) {
		return fmt.Errorf("sections index out of bounds")
	}
	numFields, size := binary.Uvarint(sb.mem[pos:])
	if size <= 0 {
		return fmt.Errorf("invalid field count")
	}
	pos += uint64(size)
	if numFields > math.MaxUint16 || numFields > (uint64(len(sb.mem))-pos)/8 {
		return fmt.Errorf("field count %d out of bounds", numFields)
	}
	sb.incrementBytesRead(uint64(size) + 8*numFields)
	for fieldID := uint64(0); fieldID < numFields; fieldID++ {
		addr := binary.BigEndian.Uint64(sb.mem[pos : pos+8])
		pos += 8
		end := sb.sectionsIndexOffset
		if fieldID+1 < numFields {
			end = binary.BigEndian.Uint64(sb.mem[pos : pos+8])
		}
		fieldSectionMap, err := sb.loadField(uint16(fieldID), addr, end)
		if err != nil {
			return err
		}
		sb.fieldsSectionsMap = append(sb.fieldsSectionsMap, fieldSectionMap)
	}

	return nil
}

func (sb *SegmentBase) loadField(fieldID uint16, pos, end uint64) ([]uint64, error) {
	if pos >= end || end > sb.sectionsIndexOffset {
		return nil, fmt.Errorf("field offset %d out of bounds", pos)
	}

	reader := newMemUvarintReader(sb.mem[pos:end])
	fieldNameLen, err := reader.ReadUvarint()
	if err != nil {
		return nil, fmt.Errorf("invalid field name length: %w", err)
	}
	fieldName, err := reader.readBytes(fieldNameLen)
	if err != nil {
		return nil, fmt.Errorf("invalid field name: %w", err)
	}
	fieldOptions, err := reader.ReadUvarint()
	if err != nil {
		return nil, fmt.Errorf("invalid options for field %q: %w", fieldName, err)
	}
	fieldSectionMap, err := readFieldSections(reader)
	if err != nil {
		return nil, fmt.Errorf("invalid sections for field %q: %w", fieldName, err)
	}
	documentCount, err := reader.ReadUvarint()
	if err != nil {
		return nil, fmt.Errorf("invalid document count for field %q", fieldName)
	}
	sumTotalTermFrequency, err := reader.ReadUvarint()
	if err != nil {
		return nil, fmt.Errorf("invalid total term frequency for field %q", fieldName)
	}
	name := string(fieldName)
	sb.fieldsInv = append(sb.fieldsInv, name)
	sb.fieldsMap[name] = fieldID + 1
	sb.fieldsOptions[name] = index.FieldIndexingOptions(fieldOptions)
	sb.fieldStats = append(sb.fieldStats, fieldStats{
		documentCount:         documentCount,
		sumTotalTermFrequency: sumTotalTermFrequency,
	})

	sb.incrementBytesRead(uint64(reader.C) + fieldNameLen)
	return fieldSectionMap, nil
}

func readFieldSections(reader *memUvarintReader) ([]uint64, error) {
	count, err := reader.ReadUvarint()
	if err != nil || count > NumSections {
		return nil, fmt.Errorf("invalid section count")
	}
	sections := make([]uint64, NumSections)
	for range count {
		typeBytes, err := reader.readBytes(2)
		if err != nil {
			return nil, err
		}
		addrBytes, err := reader.readBytes(8)
		if err != nil {
			return nil, err
		}
		switch sectionType := binary.BigEndian.Uint16(typeBytes); sectionType {
		case SectionInvertedTextIndex:
			sections[SectionInvertedTextIndex] = binary.BigEndian.Uint64(addrBytes)
		case SectionVectorIndex:
			sections[SectionVectorIndex] = binary.BigEndian.Uint64(addrBytes)
		default:
			return nil, fmt.Errorf("invalid field section type %d", sectionType)
		}
	}
	return sections, nil
}

func (sb *SegmentBase) Dictionary(field string) (segment.TermDictionary, error) {
	dict, err := sb.dictionary(field)
	if err == nil && dict == nil {
		return emptyDictionary, nil
	}
	return dict, err
}

// DictionaryCardinality reads the shared FST without constructing a mutable
// vellum reader just to obtain the field statistics for BM25.
func (sb *SegmentBase) DictionaryCardinality(field string) (int, error) {
	fst, _, err := sb.dictionaryFST(field)
	if fst == nil || err != nil {
		return 0, err
	}
	return fst.Len(), nil
}

func (sb *SegmentBase) dictionaryFST(field string) (*vellum.FST, uint64, error) {
	fieldIDPlus1 := sb.fieldsMap[field]
	if fieldIDPlus1 == 0 {
		return nil, 0, nil
	}
	pos := sb.fieldsSectionsMap[fieldIDPlus1-1][SectionInvertedTextIndex]
	if pos == 0 {
		return nil, 0, nil
	}
	dictLoc, err := sb.dictionaryLocation(pos)
	if err != nil {
		return nil, 0, fmt.Errorf("dictionary for field %s: %w", field, err)
	}
	fst, n, err := sb.invIndexCache.loadOrCreate(fieldIDPlus1-1, sb.mem[dictLoc:])
	if err != nil {
		return nil, 0, fmt.Errorf("dictionary for field %s: %w", field, err)
	}
	return fst, n, nil
}

func (sb *SegmentBase) dictionary(field string) (*Dictionary, error) {
	fst, n, err := sb.dictionaryFST(field)
	if err != nil || fst == nil {
		return nil, err
	}
	rv := &Dictionary{sb: sb, field: field, fieldID: sb.fieldsMap[field] - 1, fst: fst, bytesRead: n}
	rv.fstReader, err = fst.Reader()
	if err != nil {
		return nil, fmt.Errorf("dictionary for field %s, vellum reader err: %w", field, err)
	}
	return rv, nil
}

type visitDocumentCtx struct {
	buf      []byte
	reader   bytes.Reader
	segment  *SegmentBase
	blockNum uint64
}

const maxVisitDocumentCtxBufCap = 1 << 20

var visitDocumentCtxPool = sync.Pool{
	New: func() interface{} {
		reuse := &visitDocumentCtx{}
		return reuse
	},
}

func getVisitDocumentCtx() *visitDocumentCtx {
	return visitDocumentCtxPool.Get().(*visitDocumentCtx)
}

func putVisitDocumentCtx(vdc *visitDocumentCtx) {
	vdc.segment = nil
	vdc.blockNum = 0
	vdc.reader.Reset(nil)
	if cap(vdc.buf) <= maxVisitDocumentCtxBufCap {
		vdc.buf = vdc.buf[:0]
		visitDocumentCtxPool.Put(vdc)
	}
}

func (sb *SegmentBase) VisitStoredFields(num uint64, visitor segment.StoredFieldValueVisitor) error {
	vdc := getVisitDocumentCtx()
	defer putVisitDocumentCtx(vdc)
	return sb.visitStoredFields(vdc, num, visitor)
}

// VisitStoredFieldsBatch visits sorted document numbers, reusing each decoded stored block.
func (sb *SegmentBase) VisitStoredFieldsBatch(nums []uint64,
	visitor func(num uint64, field string, typ byte, value []byte, pos []uint64) bool) error {
	vdc := getVisitDocumentCtx()
	defer putVisitDocumentCtx(vdc)
	for _, num := range nums {
		err := sb.visitStoredFields(vdc, num, func(field string, typ byte, value []byte, pos []uint64) bool {
			return visitor(num, field, typ, value, pos)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (sb *SegmentBase) visitStoredFields(vdc *visitDocumentCtx, num uint64,
	visitor segment.StoredFieldValueVisitor) error {
	if num < sb.numDocs {
		meta, uncompressed, err := sb.getDocStoredMetaAndData(vdc, num)
		if err != nil {
			return err
		}

		vdc.reader.Reset(meta)
		keepGoing := true
		for keepGoing {
			field, err := binary.ReadUvarint(&vdc.reader)
			if err == io.EOF {
				break
			}
			if err != nil {
				return err
			}
			if field >= uint64(len(sb.fieldsInv)) {
				return fmt.Errorf("stored field ID %d out of bounds", field)
			}
			offset, err := binary.ReadUvarint(&vdc.reader)
			if err != nil {
				return err
			}
			l, err := binary.ReadUvarint(&vdc.reader)
			if err != nil {
				return err
			}
			if offset > uint64(len(uncompressed)) || l > uint64(len(uncompressed))-offset {
				return fmt.Errorf("stored field value out of bounds")
			}
			value := uncompressed[offset : offset+l]
			keepGoing = visitor(sb.fieldsInv[field], byte('t'), value, nil)
		}
	}
	return nil
}

func (sb *SegmentBase) DocID(num uint64) ([]byte, error) {
	if num >= sb.numDocs {
		return nil, nil
	}

	vdc := getVisitDocumentCtx()
	defer putVisitDocumentCtx(vdc)

	meta, uncompressed, err := sb.getDocStoredMetaAndData(vdc, num)
	if err != nil {
		return nil, err
	}

	vdc.reader.Reset(meta)
	field, err := binary.ReadUvarint(&vdc.reader)
	if err != nil {
		return nil, err
	}
	if field != 0 || field >= uint64(len(sb.fieldsInv)) {
		return nil, fmt.Errorf("stored _id field missing for doc %d", num)
	}
	offset, err := binary.ReadUvarint(&vdc.reader)
	if err != nil {
		return nil, err
	}
	l, err := binary.ReadUvarint(&vdc.reader)
	if err != nil {
		return nil, err
	}
	if offset > uint64(len(uncompressed)) || l > uint64(len(uncompressed))-offset {
		return nil, fmt.Errorf("stored document ID out of bounds")
	}
	idFieldVal := append([]byte(nil), uncompressed[offset:offset+l]...)

	return idFieldVal, nil
}

func (sb *SegmentBase) Count() uint64 {
	return sb.numDocs
}

func (sb *SegmentBase) DocNumbers(ids []string) (*roaring.Bitmap, error) {
	rv := roaring.New()
	if len(ids) == 0 {
		return rv, nil
	}
	idDict, err := sb.dictionary(blugeidx.IDFieldName)
	if err != nil {
		return nil, err
	}
	if idDict == nil || idDict.fst == nil || idDict.fst.Len() == 0 {
		return rv, nil
	}
	maxKey, err := idDict.fst.GetMaxKey()
	if err != nil {
		return nil, err
	}
	maxID := string(maxKey)
	postingsList := emptyPostingsList
	for _, id := range ids {
		if id > maxID {
			continue
		}
		postingsList, err = idDict.postingsList([]byte(id), nil, postingsList)
		if err != nil {
			return nil, err
		}
		postingsList.OrInto(rv)
	}

	return rv, nil
}

func (sb *SegmentBase) Fields() []string {
	return sb.fieldsInv
}

func (s *Segment) Path() string {
	return s.path
}

func (s *Segment) Close() (err error) {
	return s.DecRef()
}

func (s *Segment) closeActual() (err error) {
	s.invIndexCache.Clear()

	if s.mm != nil {
		err = s.mm.Unmap()
	}
	if s.f != nil {
		err2 := s.f.Close()
		if err == nil {
			err = err2
		}
	}

	return
}

func (s *Segment) Data() []byte {
	return s.mm
}

func (s *Segment) CRC() uint32 {
	return s.crc
}

func (s *Segment) Version() uint32 {
	return s.version
}

func (s *Segment) ChunkMode() uint32 {
	return s.chunkMode
}

func (s *Segment) SectionsIndexOffset() uint64 {
	return s.sectionsIndexOffset
}

func (s *Segment) StoredIndexOffset() uint64 {
	return s.storedIndexOffset
}

func (s *Segment) NumDocs() uint64 {
	return s.numDocs
}

func (s *Segment) DictAddr(field string) (uint64, error) {
	fieldIDPlus1, ok := s.fieldsMap[field]
	if !ok {
		return 0, fmt.Errorf("no such field '%s'", field)
	}
	dictStart := s.fieldsSectionsMap[fieldIDPlus1-1][SectionInvertedTextIndex]
	if dictStart == 0 {
		return 0, fmt.Errorf("no dictionary for field '%s'", field)
	}
	return s.dictionaryLocation(dictStart)
}

func (sb *SegmentBase) dictionaryLocation(pos uint64) (uint64, error) {
	if pos >= uint64(len(sb.mem)) {
		return 0, fmt.Errorf("dictionary section offset %d out of bounds", pos)
	}
	reader := newMemUvarintReader(sb.mem[pos:])
	for entry := 0; entry < 2; entry++ {
		if _, err := reader.ReadUvarint(); err != nil {
			return 0, err
		}
	}
	dictLoc, err := reader.ReadUvarint()
	if err != nil {
		return 0, err
	}
	if dictLoc >= uint64(len(sb.mem)) {
		return 0, fmt.Errorf("dictionary offset %d out of bounds", dictLoc)
	}
	return dictLoc, nil
}

func (sb *SegmentBase) loadDvReaders() error {
	if sb.numDocs == 0 {
		return nil
	}
	readers := make([]*docValueReader, len(sb.fieldsInv))
	sb.fieldDvReaders[SectionInvertedTextIndex] = readers
	var previousEnd uint64
	for fieldID, sections := range sb.fieldsSectionsMap {
		field := sb.fieldsInv[fieldID]
		pos := sections[SectionInvertedTextIndex]
		if pos == 0 || !sb.fieldsOptions[field].IncludeDocValues() {
			continue
		}
		if pos >= uint64(len(sb.mem)) {
			return fmt.Errorf("docvalue section offset %d out of bounds", pos)
		}
		start, n := binary.Uvarint(sb.mem[pos:])
		if n <= 0 {
			return fmt.Errorf("invalid docvalue start")
		}
		end, m := binary.Uvarint(sb.mem[pos+uint64(n):])
		if m <= 0 {
			return fmt.Errorf("invalid docvalue end")
		}
		if start != fieldNotUninverted && (start < previousEnd || end > pos) {
			return fmt.Errorf("docvalue section %q overlaps another section", field)
		}
		sb.incrementBytesRead(uint64(n + m))
		reader, err := sb.loadFieldDocValueReader(field, start, end)
		if err != nil {
			return err
		}
		if reader != nil {
			previousEnd = end
			readers[fieldID] = reader
			if field == blugeidx.IDFieldName {
				sb.idValues = newIDValueCache(sb.numDocs, len(reader.chunkOffsets))
			}
			sb.fieldDvNames = append(sb.fieldDvNames, field)
		}
	}
	return nil
}
