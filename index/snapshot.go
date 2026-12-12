//  Copyright (c) 2020 Couchbase, Inc.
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

package index

import (
	"bufio"
	"bytes"
	"cmp"
	"container/heap"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/RoaringBitmap/roaring/v2"

	"github.com/fy0/bluge/internal/idblock"
	segment "github.com/fy0/bluge/segment"
)

type asyncSegmentResult struct {
	dict    segment.Dictionary
	dictItr segment.DictionaryIterator

	index int
	docs  *roaring.Bitmap

	err error
}

type Snapshot struct {
	parent     *Writer
	segment    []*segmentSnapshot
	offsets    []uint64
	epoch      uint64
	size       int
	creator    string
	standalone bool // OpenReader has no writer root to compare against.

	m    sync.Mutex // Protects the fields that follow.
	refs int64

	poolMu  sync.Mutex
	idle    []*postingsIterator
	columns postingColumns
}

func (i *Snapshot) Epoch() uint64 { return i.epoch }

func (i *Snapshot) Segments() []SegmentSnapshot {
	rv := make([]SegmentSnapshot, len(i.segment))
	for j := range i.segment {
		rv[j] = i.segment[j]
	}
	return rv
}

func (i *Snapshot) addRef() {
	i.m.Lock()
	i.refs++
	i.m.Unlock()
}

func (i *Snapshot) decRef() (err error) {
	i.m.Lock()
	i.refs--
	if i.refs == 0 {
		i.columns.close()
		for _, s := range i.segment {
			if s != nil && s.segment != nil {
				err2 := s.segment.DecRef()
				if err == nil {
					err = err2
				}
			}
		}
	}
	i.m.Unlock()
	return err
}

func (i *Snapshot) Close() error {
	return i.decRef()
}

func (i *Snapshot) Size() int {
	return i.size + int(i.columns.bytes.Load())
}

func (i *Snapshot) updateSize() {
	i.size += reflectStaticSizeIndexSnapshot
	for _, s := range i.segment {
		i.size += s.Size()
	}
}

func (i *Snapshot) newDictionary(field string,
	makeItr func(i segment.Dictionary) segment.DictionaryIterator,
	randomLookup bool) (*dictionary, error) {
	results := make(chan *asyncSegmentResult)
	for _, seg := range i.segment {
		go func(segment *segmentSnapshot) {
			dict, err := segment.segment.Dictionary(field)
			if err != nil {
				results <- &asyncSegmentResult{err: err}
			} else {
				if randomLookup {
					results <- &asyncSegmentResult{dict: dict}
				} else {
					results <- &asyncSegmentResult{dictItr: makeItr(dict)}
				}
			}
		}(seg)
	}

	var err error
	rv := &dictionary{
		snapshot: i,
		cursors:  make([]*segmentDictCursor, 0, len(i.segment)),
	}
	for count := 0; count < len(i.segment); count++ {
		asr := <-results
		if asr.err != nil && err == nil {
			err = asr.err
		} else {
			if !randomLookup {
				next, err2 := asr.dictItr.Next()
				if err2 != nil && err == nil {
					err = err2
				}
				if next != nil {
					rv.cursors = append(rv.cursors, &segmentDictCursor{
						itr:  asr.dictItr,
						curr: next,
					})
				}
			} else {
				rv.cursors = append(rv.cursors, &segmentDictCursor{
					dict: asr.dict,
				})
			}
		}
	}
	// after ensuring we've read all items on channel
	if err != nil {
		return nil, err
	}

	if !randomLookup {
		// prepare heap
		heap.Init(rv)
	}

	return rv, nil
}

func (i *Snapshot) DictionaryLookup(field string) (segment.DictionaryLookup, error) {
	return i.newDictionary(field, nil, true)
}

func (i *Snapshot) DictionaryIterator(field string, automaton segment.Automaton, start, end []byte) (
	segment.DictionaryIterator, error) {
	return i.newDictionary(field, func(i segment.Dictionary) segment.DictionaryIterator {
		return i.Iterator(automaton, start, end)
	}, false)
}

func (i *Snapshot) Fields() ([]string, error) {
	fieldsMap := map[string]struct{}{}
	for _, seg := range i.segment {
		fields := seg.Fields()
		for _, field := range fields {
			fieldsMap[field] = struct{}{}
		}
	}
	rv := make([]string, 0, len(fieldsMap))
	for k := range fieldsMap {
		rv = append(rv, k)
	}
	return rv, nil
}

type collectionStats struct {
	totalDocCount    uint64
	docCount         uint64
	sumTotalTermFreq uint64
	uniqueTermCount  uint64
}

func (c *collectionStats) TotalDocumentCount() uint64 {
	return c.totalDocCount
}

func (c *collectionStats) DocumentCount() uint64 {
	return c.docCount
}

func (c *collectionStats) SumTotalTermFrequency() uint64 {
	return c.sumTotalTermFreq
}

func (c *collectionStats) UniqueTermCount() uint64 {
	return c.uniqueTermCount
}

func (c *collectionStats) Merge(other segment.CollectionStats) {
	c.totalDocCount += other.TotalDocumentCount()
	c.docCount += other.DocumentCount()
	c.sumTotalTermFreq += other.SumTotalTermFrequency()
	if extended, ok := other.(segment.UniqueTermStats); ok {
		c.uniqueTermCount += extended.UniqueTermCount()
	}
}

func (i *Snapshot) CollectionStats(field string) (segment.CollectionStats, error) {
	// first handle case where this is a virtual field
	if vFields, ok := i.parent.config.virtualFields[field]; ok {
		for _, vField := range vFields {
			if field == vField.Name() {
				totalDocCount, _ := i.Count()
				return &collectionStats{
					totalDocCount:    totalDocCount,
					docCount:         totalDocCount,
					sumTotalTermFreq: totalDocCount,
					uniqueTermCount:  1,
				}, nil
			}
		}
	}

	// FIXME just making this work for now, possibly should be async
	var rv segment.CollectionStats
	for _, seg := range i.segment {
		segStats, err := seg.segment.CollectionStats(field)
		if err != nil {
			return nil, err
		}
		if rv == nil {
			rv = segStats
		} else {
			rv.Merge(segStats)
		}
	}
	return rv, nil
}

func (i *Snapshot) Count() (uint64, error) {
	var rv uint64
	for _, seg := range i.segment {
		rv += seg.Count()
	}
	return rv, nil
}

func (i *Snapshot) postingsIteratorAll(term string) (segment.PostingsIterator, error) {
	results := make(chan *asyncSegmentResult)
	for index, seg := range i.segment {
		go func(index int, segment *segmentSnapshot) {
			results <- &asyncSegmentResult{
				index: index,
				docs:  segment.DocNumbersLive(),
			}
		}(index, seg)
	}

	return i.newPostingsIteratorAll(term, results)
}

func (i *Snapshot) newPostingsIteratorAll(term string, results chan *asyncSegmentResult) (segment.PostingsIterator, error) {
	rv := &postingsIteratorAll{
		preAlloc: virtualPosting{
			term: term,
		},
		snapshot:  i,
		iterators: make([]roaring.IntPeekable, len(i.segment)),
	}
	var err error
	for count := 0; count < len(i.segment); count++ {
		asr := <-results
		if asr.err != nil {
			if err == nil {
				// returns the first error encountered
				err = asr.err
			}
		} else if err == nil {
			rv.iterators[asr.index] = asr.docs.Iterator()
		}
	}

	if err != nil {
		return nil, err
	}

	return rv, nil
}

func (i *Snapshot) VisitStoredFields(number uint64, visitor segment.StoredFieldVisitor) error {
	segmentIndex, localDocNum := i.segmentIndexAndLocalDocNumFromGlobal(number)

	for _, vFields := range i.parent.config.virtualFields {
		for _, vField := range vFields {
			if vField.Store() {
				cont := visitor(vField.Name(), vField.Value())
				if !cont {
					return nil
				}
			}
		}
	}
	err := i.segment[segmentIndex].VisitDocument(localDocNum, func(name string, val []byte) bool {
		return visitor(name, val)
	})
	if err != nil {
		return err
	}
	return nil
}

const documentIDField = "_id"

func (i *Snapshot) validateDocumentNumbers(numbers []uint64) error {
	var limit uint64
	if last := len(i.segment) - 1; last >= 0 {
		limit = i.offsets[last] + i.segment[last].segment.Count()
	}
	for _, number := range numbers {
		if number >= limit {
			return fmt.Errorf("document number %d out of range (snapshot has %d document slots)", number, limit)
		}
	}
	return nil
}

// VisitStoredFieldsBatch visits stored fields in segment and block order, not input order.
// Stored virtual fields are visited first within each segment. Returning false skips only
// the current document's remaining fields. Like VisitStoredFields, numbers can address deleted slots.
func (i *Snapshot) VisitStoredFieldsBatch(numbers []uint64, visitor segment.BatchStoredFieldVisitor) error {
	if len(numbers) == 0 {
		return nil
	}
	if err := i.validateDocumentNumbers(numbers); err != nil {
		return err
	}
	ordered := slices.Clone(numbers)
	slices.Sort(ordered)
	var virtual []segment.Field
	for _, fields := range i.parent.config.virtualFields {
		for _, field := range fields {
			if field.Store() {
				virtual = append(virtual, field)
			}
		}
	}
	for len(ordered) > 0 {
		segIndex, _ := i.segmentIndexAndLocalDocNumFromGlobal(ordered[0])
		limit := i.offsets[segIndex] + i.segment[segIndex].segment.Count()
		end := sort.Search(len(ordered), func(pos int) bool { return ordered[pos] >= limit })
		if err := i.visitStoredFieldGroup(segIndex, ordered[:end], virtual, visitor); err != nil {
			return err
		}
		ordered = ordered[end:]
	}
	return nil
}

func (i *Snapshot) visitStoredFieldGroup(segIndex int, numbers []uint64, virtual []segment.Field,
	visitor segment.BatchStoredFieldVisitor) error {
	offset := i.offsets[segIndex]
	localNumbers := numbers[:0]
	for _, number := range numbers {
		if visitVirtualStoredFields(number, virtual, visitor) {
			localNumbers = append(localNumbers, number-offset)
		}
	}
	if len(localNumbers) == 0 {
		return nil
	}
	seg := i.segment[segIndex]
	if batch, ok := seg.segment.UnderlyingSegment().(segment.StoredFieldBatchReader); ok {
		return batch.VisitStoredFieldsBatch(localNumbers, func(local uint64, field string, value []byte) bool {
			return visitor(offset+local, field, value)
		})
	}
	for _, local := range localNumbers {
		if err := seg.VisitDocument(local, func(field string, value []byte) bool {
			return visitor(offset+local, field, value)
		}); err != nil {
			return err
		}
	}
	return nil
}

func visitVirtualStoredFields(number uint64, virtual []segment.Field, visitor segment.BatchStoredFieldVisitor) bool {
	for _, field := range virtual {
		if !visitor(number, field.Name(), field.Value()) {
			return false
		}
	}
	return true
}

type documentIDRequest struct {
	number   uint64
	position int
}

// DocumentIDs resolves identifiers in input order, using stored fields for missing or ambiguous doc values.
func (i *Snapshot) DocumentIDs(numbers []uint64) ([]string, error) {
	if len(numbers) == 0 {
		return nil, nil
	}
	if err := i.validateDocumentNumbers(numbers); err != nil {
		return nil, err
	}
	requests := make([]documentIDRequest, len(numbers))
	for pos, number := range numbers {
		requests[pos] = documentIDRequest{number: number, position: pos}
	}
	slices.SortFunc(requests, func(a, b documentIDRequest) int { return cmp.Compare(a.number, b.number) })
	ids := make([]string, len(numbers))
	var missing []uint64
	var values segment.DocumentValueReader
	var offset, limit uint64
	virtualID, hasVirtualID := i.virtualStoredID()
	for _, request := range requests {
		if request.number >= limit {
			segIndex, _ := i.segmentIndexAndLocalDocNumFromGlobal(request.number)
			seg := i.segment[segIndex].segment
			var err error
			values, err = seg.DocumentValueReader([]string{documentIDField})
			if err != nil {
				return nil, err
			}
			offset = i.offsets[segIndex]
			limit = offset + seg.Count()
		}
		id, calls, err := readDocumentID(values, request.number-offset)
		if err != nil {
			return nil, err
		}
		if calls != 1 {
			missing = append(missing, request.number)
			continue
		}
		if hasVirtualID {
			id = virtualID
		}
		ids[request.position] = id
	}
	if err := i.fillStoredDocumentIDs(ids, requests, missing); err != nil {
		return nil, err
	}
	return ids, nil
}

func (i *Snapshot) virtualStoredID() (string, bool) {
	for _, field := range i.parent.config.virtualFields[documentIDField] {
		if field.Store() {
			return string(field.Value()), true
		}
	}
	return "", false
}

func readDocumentID(values segment.DocumentValueReader, number uint64) (string, int, error) {
	var id string
	calls := 0
	err := values.VisitDocumentValues(number, func(_ string, value []byte) {
		calls++
		if calls == 1 {
			id = string(value)
		}
	})
	return id, calls, err
}

func (i *Snapshot) fillStoredDocumentIDs(ids []string, requests []documentIDRequest, missing []uint64) error {
	if len(missing) == 0 {
		return nil
	}
	stored := make(map[uint64]string, len(missing))
	err := i.VisitStoredFieldsBatch(missing, func(number uint64, field string, value []byte) bool {
		if field == documentIDField {
			stored[number] = string(value)
			return false
		}
		return true
	})
	if err != nil {
		return err
	}
	for _, request := range requests {
		if id, ok := stored[request.number]; ok {
			ids[request.position] = id
		}
	}
	return nil
}

// DocNumbersByIDs resolves the first live document number for each matching identifier.
func (i *Snapshot) DocNumbersByIDs(ids []string) (map[string]uint64, error) {
	found := make(map[string]uint64, len(ids))
	pending := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		pending[id] = struct{}{}
	}
	for segIndex, seg := range i.segment {
		if len(pending) == 0 {
			break
		}
		if err := lookupDocumentNumbersByID(seg, i.offsets[segIndex], pending, found); err != nil {
			return nil, err
		}
	}
	return found, nil
}

func lookupDocumentNumbersByID(seg *segmentSnapshot, offset uint64, pending map[string]struct{}, found map[string]uint64) (err error) {
	dict, err := seg.segment.Dictionary(documentIDField)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := dict.Close(); err == nil {
			err = closeErr
		}
	}()
	var postings segment.PostingsList
	for id := range pending {
		postings, err = dict.PostingsList([]byte(id), seg.deleted, postings)
		if err != nil {
			return err
		}
		if postings.Count() == 0 {
			continue
		}
		number, ok, err := firstPostingNumber(postings)
		if err != nil {
			return err
		}
		if ok {
			found[id] = offset + number
			delete(pending, id)
		}
	}
	return nil
}

func firstPostingNumber(postings segment.PostingsList) (number uint64, ok bool, err error) {
	iterator, err := postings.Iterator(false, false, false, nil)
	if err != nil {
		return 0, false, err
	}
	defer func() {
		if closeErr := iterator.Close(); err == nil {
			err = closeErr
		}
	}()
	posting, err := iterator.Next()
	if err != nil || posting == nil {
		return 0, false, err
	}
	return posting.Number(), true, nil
}

func (i *Snapshot) segmentIndexAndLocalDocNumFromGlobal(docNum uint64) (segmentIndex int, localDocNum uint64) {
	segmentIndex = sort.Search(len(i.offsets),
		func(x int) bool {
			return i.offsets[x] > docNum
		}) - 1

	localDocNum = docNum - i.offsets[segmentIndex]
	return segmentIndex, localDocNum
}

func (i *Snapshot) PostingsIterator(term []byte, field string, includeFreq,
	includeNorm, includeTermVectors bool) (segment.PostingsIterator, error) {
	if vFields, ok := i.parent.config.virtualFields[field]; ok {
		for _, vField := range vFields {
			if vField.Index() {
				var match bool
				vField.EachTerm(func(vFieldTerm segment.FieldTerm) {
					if bytes.Equal(vFieldTerm.Term(), term) {
						match = true
					}
				})
				if match {
					return i.postingsIteratorAll(string(term))
				}
			}
		}
	}

	rv := i.allocPostingsIterator(field)

	rv.term = term
	rv.field = field
	rv.snapshot = i
	if rv.postings == nil {
		rv.postings = make([]segment.PostingsList, len(i.segment))
	}
	if rv.iterators == nil {
		rv.iterators = make([]segment.PostingsIterator, len(i.segment))
	}
	rv.segmentOffset = 0
	rv.includeFreq = includeFreq
	rv.includeNorm = includeNorm
	rv.includeTermVectors = includeTermVectors
	rv.currPosting = nil
	rv.nextID = 0
	rv.impactState = 0
	rv.intersected = false

	if rv.dicts == nil {
		rv.dicts = make([]segment.Dictionary, len(i.segment))
		for i, seg := range i.segment {
			dict, err := seg.segment.Dictionary(field)
			if err != nil {
				return nil, err
			}
			rv.dicts[i] = dict
		}
	}

	for i, seg := range i.segment {
		pl, err := rv.dicts[i].PostingsList(term, seg.deleted, rv.postings[i])
		if err != nil {
			return nil, err
		}
		rv.postings[i] = pl
		rv.iterators[i], err = pl.Iterator(includeFreq, includeNorm, includeTermVectors, rv.iterators[i])
		if err != nil {
			return nil, err
		}
	}
	atomic.AddUint64(&i.parent.stats.TotTermSearchersStarted, uint64(1))
	return rv, nil
}

func (i *Snapshot) allocPostingsIterator(field string) *postingsIterator {
	i.poolMu.Lock()
	defer i.poolMu.Unlock()
	// Prefer the most recently returned decoder. Dictionaries belong to one
	// field and must never be reused for a different one.
	last := len(i.idle) - 1
	for j := last; j >= 0; j-- {
		if it := i.idle[j]; it.field == field {
			i.idle[j], i.idle[last] = i.idle[last], nil
			i.idle = i.idle[:last]
			return it
		}
	}
	return &postingsIterator{recycle: true}
}

// Bound retention after spikes in query width or concurrency. Every idle
// iterator holds dictionaries and decoders for all segments in this snapshot.
const maxPooledIterators = 64
const maxPooledSegmentIterators = 1024

func (i *Snapshot) recyclePostingsIterator(tfr *postingsIterator) {
	if !tfr.recycle {
		// Do not recycle an optimized unadorned term field reader (used for
		// ConjunctionUnadorned or DisjunctionUnadorned), during when a fresh
		// roaring.Bitmap is built by AND-ing or OR-ing individual bitmaps,
		// and we'll need to release them for GC. (See MB-40916)
		return
	}

	if !i.standalone {
		i.parent.rootLock.RLock()
		current := i == i.parent.root
		i.parent.rootLock.RUnlock()
		if !current {
			return
		}
	}

	tfr.term = nil
	tfr.currPosting = nil
	i.poolMu.Lock()
	defer i.poolMu.Unlock()
	if len(i.idle) >= maxPooledIterators || (len(i.idle)+1)*len(i.segment) > maxPooledSegmentIterators {
		return
	}
	i.idle = append(i.idle, tfr)
}

func (i *Snapshot) unadornedPostingsIterator(
	term []byte, field string) *postingsIterator {
	// This IndexSnapshotTermFieldReader will not be recycled, more
	// conversation here: https://github.com/blevesearch/bleve/pull/1438
	return &postingsIterator{
		term:               term,
		field:              field,
		snapshot:           i,
		iterators:          make([]segment.PostingsIterator, len(i.segment)),
		segmentOffset:      0,
		includeFreq:        false,
		includeNorm:        false,
		includeTermVectors: false,
		recycle:            false,
	}
}

const blugeSnapshotFormatVersion1 = 1
const blugeSnapshotFormatVersion = blugeSnapshotFormatVersion1
const crcWidth = 4

func (i *Snapshot) WriteTo(w io.Writer, _ chan struct{}) (int64, error) {
	bw := bufio.NewWriter(w)
	chw := newCountHashWriter(bw)

	var bytesWritten int64
	var intBuf = make([]byte, binary.MaxVarintLen64)
	// write the bluge snapshot format version number
	n := binary.PutUvarint(intBuf, uint64(blugeSnapshotFormatVersion))
	sz, err := chw.Write(intBuf[:n])
	if err != nil {
		return bytesWritten, fmt.Errorf("error writing snapshot %d: %w", i.epoch, err)
	}
	bytesWritten += int64(sz)

	// write number of segments
	n = binary.PutUvarint(intBuf, uint64(len(i.segment)))
	sz, err = chw.Write(intBuf[:n])
	if err != nil {
		return bytesWritten, fmt.Errorf("error writing snapshot %d: %w", i.epoch, err)
	}
	bytesWritten += int64(sz)

	for _, segmentSnapshot := range i.segment {
		sz, err = recordSegment(chw, segmentSnapshot, segmentSnapshot.id, segmentSnapshot.segment.Type(), segmentSnapshot.segment.Version())
		if err != nil {
			return bytesWritten, fmt.Errorf("error writing snapshot %d: %w", i.epoch, err)
		}
		bytesWritten += int64(sz)
	}

	// write crc32 at end of file
	crc32 := chw.Sum32()
	binary.BigEndian.PutUint32(intBuf, crc32)
	sz, err = chw.Write(intBuf[:crcWidth])
	if err != nil {
		return bytesWritten, fmt.Errorf("error writing snapshot %d: %w", i.epoch, err)
	}
	bytesWritten += int64(sz)

	err = bw.Flush()
	if err != nil {
		return bytesWritten, err
	}

	return bytesWritten, nil
}

func recordSegment(w io.Writer, snapshot *segmentSnapshot, id uint64, typ string, ver uint32) (int, error) {
	var bytesWritten int
	var intBuf = make([]byte, binary.MaxVarintLen64)
	// record type
	sz, err := writeVarLenString(w, intBuf, typ)
	if err != nil {
		return bytesWritten, err
	}
	bytesWritten += sz

	// record version
	binary.BigEndian.PutUint32(intBuf, ver)
	sz, err = w.Write(intBuf[:4])
	if err != nil {
		return bytesWritten, err
	}
	bytesWritten += sz

	// record segment id
	n := binary.PutUvarint(intBuf, id)
	sz, err = w.Write(intBuf[:n])
	if err != nil {
		return bytesWritten, err
	}
	bytesWritten += sz

	// record deleted bits
	if snapshot.deleted != nil {
		var deletedBytes []byte
		deletedBytes, err = snapshot.deleted.ToBytes()
		if err != nil {
			return bytesWritten, err
		}
		// first length
		n := binary.PutUvarint(intBuf, uint64(len(deletedBytes)))
		sz, err = w.Write(intBuf[:n])
		if err != nil {
			return bytesWritten, err
		}
		bytesWritten += sz

		// then data
		sz, err = w.Write(deletedBytes)
		if err != nil {
			return bytesWritten, err
		}
		bytesWritten += sz
	} else {
		n := binary.PutUvarint(intBuf, 0)
		sz, err = w.Write(intBuf[:n])
		if err != nil {
			return bytesWritten, err
		}
		bytesWritten += sz
	}

	return bytesWritten, nil
}

func writeVarLenString(w io.Writer, intBuf []byte, str string) (int, error) {
	var bytesWritten int
	n := binary.PutUvarint(intBuf, uint64(len(str)))
	sz, err := w.Write(intBuf[:n])
	if err != nil {
		return bytesWritten, err
	}
	bytesWritten += sz
	sz, err = w.Write([]byte(str))
	if err != nil {
		return bytesWritten, err
	}
	bytesWritten += sz
	return bytesWritten, nil
}

func (i *Snapshot) ReadFrom(r io.Reader) (int64, error) {
	br := bufio.NewReader(r)

	snapshotFormatVersion, size, err := readSnapshotUvarint(br)
	if err != nil {
		return 0, fmt.Errorf("error reading snapshot format version %d: %w", i.epoch, err)
	}

	if snapshotFormatVersion == blugeSnapshotFormatVersion1 {
		n, err := i.readFromVersion1(br)
		return n + int64(size), err
	}

	return int64(size), fmt.Errorf("unsupported snapshot format version: %d", snapshotFormatVersion)
}

func (i *Snapshot) readFromVersion1(br *bufio.Reader) (int64, error) {
	numSegments, size, err := readSnapshotUvarint(br)
	if err != nil {
		return 0, fmt.Errorf("error reading snapshot number of segments %d: %w", i.epoch, err)
	}
	bytesRead := int64(size)

	for j := uint64(0); j < numSegments; j++ {
		segmentBytesRead, ss, err := i.readSegmentSnapshot(br)
		bytesRead += segmentBytesRead
		if err != nil {
			return bytesRead, fmt.Errorf("error reading snapshot %d: %w", i.epoch, err)
		}

		i.segment = append(i.segment, ss)
	}

	return bytesRead, nil
}

func (i *Snapshot) readSegmentSnapshot(br *bufio.Reader) (int64, *segmentSnapshot, error) {
	size, segmentType, err := readVarLenString(br)
	bytesRead := int64(size)
	if err != nil {
		return bytesRead, nil, err
	}

	var verBuf [4]byte
	size, err = io.ReadFull(br, verBuf[:])
	bytesRead += int64(size)
	if err != nil {
		return bytesRead, nil, err
	}

	segmentID, size, err := readSnapshotUvarint(br)
	bytesRead += int64(size)
	if err != nil {
		return bytesRead, nil, err
	}

	ss := &segmentSnapshot{
		id:             segmentID,
		segmentType:    segmentType,
		segmentVersion: binary.BigEndian.Uint32(verBuf[:]),
	}

	delLen, size, err := readSnapshotUvarint(br)
	bytesRead += int64(size)
	if err != nil {
		return bytesRead, nil, err
	}

	if delLen > 0 {
		deletedBytes, err := readSnapshotBytes(br, delLen)
		if err != nil {
			return bytesRead, nil, err
		}
		bytesRead += int64(len(deletedBytes))

		rr := bytes.NewReader(deletedBytes)
		deletedBitmap := roaring.NewBitmap()
		_, err = deletedBitmap.ReadFrom(rr)
		if err != nil {
			return bytesRead, nil, err
		}

		if !deletedBitmap.IsEmpty() {
			ss.deleted = deletedBitmap
		}
	}
	return bytesRead, ss, nil
}

func readSnapshotUvarint(r *bufio.Reader) (uint64, int, error) {
	peek, err := r.Peek(binary.MaxVarintLen64)
	if err != nil && err != io.EOF {
		return 0, 0, err
	}
	value, size := binary.Uvarint(peek)
	if size <= 0 {
		return 0, 0, fmt.Errorf("invalid snapshot uvarint")
	}
	read, err := r.Discard(size)
	return value, read, err
}

func readSnapshotBytes(r *bufio.Reader, length uint64) ([]byte, error) {
	if length > math.MaxInt-binary.MaxVarintLen64 {
		return nil, fmt.Errorf("snapshot byte length %d out of bounds", length)
	}
	if length <= uint64(r.Buffered()) {
		data := make([]byte, int(length))
		_, err := io.ReadFull(r, data)
		return data, err
	}
	data, err := io.ReadAll(io.LimitReader(r, int64(length)))
	if err != nil {
		return nil, err
	}
	if uint64(len(data)) != length {
		return nil, io.ErrUnexpectedEOF
	}
	return data, nil
}

func readVarLenString(r *bufio.Reader) (int, string, error) {
	strLen, size, err := readSnapshotUvarint(r)
	if err != nil {
		return size, "", err
	}
	strBytes, err := readSnapshotBytes(r, strLen)
	return size + len(strBytes), string(strBytes), err
}

func (i *Snapshot) DocumentValueReader(fields []string) (
	segment.DocumentValueReader, error) {
	return &documentValueReader{i: i, fields: fields, currSegmentIndex: -1}, nil
}

// IDSortBlock returns a read-only comparison table and its half-open global
// range. A wrapper can override DocValues, as can virtual fields.
func (i *Snapshot) IDSortBlock(owner any, number uint64) (idblock.View, uint64, uint64, error) {
	if owner != i || len(i.segment) == 0 || len(i.parent.config.virtualFields[documentIDField]) != 0 {
		return idblock.View{}, 0, 0, nil
	}
	j, local := i.segmentIndexAndLocalDocNumFromGlobal(number)
	s := i.segment[j].segment
	provider, ok := s.UnderlyingSegment().(interface {
		IDSortBlock(uint64) (*idblock.Block, uint64, uint64, error)
	})
	if !ok || local >= s.Count() {
		return idblock.View{}, 0, 0, nil
	}
	b, first, end, err := provider.IDSortBlock(local)
	return b.View(), first + i.offsets[j], end + i.offsets[j], err
}

func (i *Snapshot) Backup(remote Directory, cancel chan struct{}) error {
	// first copy all the segments
	for j := range i.segment {
		err := remote.Persist(ItemKindSegment, i.segment[j].id, i.segment[j].segment, cancel)
		if err != nil {
			return fmt.Errorf("error backing up segment %d: %w", i.segment[j].id, err)
		}
	}
	// now persist ourself (snapshot)
	err := remote.Persist(ItemKindSnapshot, i.epoch, i, cancel)
	if err != nil {
		return fmt.Errorf("error backing up snapshot %d: %w", i.epoch, err)
	}

	return nil
}

type documentValueReader struct {
	i      *Snapshot
	fields []string
	sdvr   segment.DocumentValueReader

	currSegmentIndex int
}

func (dvr *documentValueReader) VisitDocumentValues(number uint64,
	visitor segment.DocumentValueVisitor) (err error) {
	segmentIndex, localDocNum := dvr.i.segmentIndexAndLocalDocNumFromGlobal(number)
	if segmentIndex >= len(dvr.i.segment) {
		return nil
	}

	if dvr.currSegmentIndex != segmentIndex {
		dvr.currSegmentIndex = segmentIndex
		sdvr, err := dvr.i.segment[dvr.currSegmentIndex].segment.DocumentValueReader(dvr.fields)
		if err != nil {
			return err
		}
		dvr.sdvr = sdvr
	}

	// handle virtual fields first
	for _, field := range dvr.fields {
		if vFields, ok := dvr.i.parent.config.virtualFields[field]; ok {
			for _, vField := range vFields {
				vField := vField
				vField.EachTerm(func(term segment.FieldTerm) {
					visitor(vField.Name(), term.Term())
				})
			}
		}
	}

	return dvr.sdvr.VisitDocumentValues(localDocNum, visitor)
}
