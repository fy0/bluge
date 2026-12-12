// Copyright (c) 2026 The Bluge Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0

package zapxbluge

import (
	"errors"
	"fmt"
	"io"

	"github.com/RoaringBitmap/roaring/v2"
	scorchseg "github.com/blevesearch/scorch_segment_api/v2"

	"github.com/fy0/bluge/internal/blugeidx"
	"github.com/fy0/bluge/internal/idblock"
	zapxtext "github.com/fy0/bluge/internal/zapxtext"
	blugeseg "github.com/fy0/bluge/segment"
)

const (
	Type    = zapxtext.Type
	Version = zapxtext.Version
)

type blugeIndexDocumentExporter interface {
	ToBlugeIndexDocument() (*blugeidx.Document, error)
}

func New(results []blugeseg.Document, normCalc func(string, int) float32,
	options blugeseg.BuildOptions) (blugeseg.Segment, uint64, error) {
	zapDocs := make([]*blugeidx.Document, len(results))
	for i, doc := range results {
		var err error
		if exporter, ok := doc.(blugeIndexDocumentExporter); ok {
			zapDocs[i], err = exporter.ToBlugeIndexDocument()
		} else {
			zapDocs[i], err = blugeidx.FromSegmentDocument(doc)
		}
		if err != nil {
			return nil, 0, fmt.Errorf("zapx-bluge: document %d (%T): %w", i, doc, err)
		}
	}
	seg, bytesWritten, err := zapxtext.New(zapDocs, normCalc, options)
	if err != nil {
		return nil, 0, err
	}
	return &segmentAdapter{inner: seg}, bytesWritten, nil
}

var errNilSegmentData = errors.New("nil segment data")

func Validate(data *blugeseg.Data) error {
	if data == nil {
		return errNilSegmentData
	}
	bytes, err := data.Read(0, data.Len())
	if err != nil {
		return err
	}
	return zapxtext.VerifyCRC(bytes)
}

func Load(data *blugeseg.Data) (blugeseg.Segment, error) {
	if data == nil {
		return nil, errNilSegmentData
	}
	bytes, err := data.Read(0, data.Len())
	if err != nil {
		return nil, err
	}
	seg, err := zapxtext.LoadBytes(bytes)
	if err != nil {
		return nil, err
	}
	return &segmentAdapter{inner: seg}, nil
}

type segmentAdapter struct {
	inner *zapxtext.SegmentBase
}

func (s *segmentAdapter) IDSortBlock(num uint64) (*idblock.Block, uint64, uint64, error) {
	return s.inner.IDSortBlock(num)
}

func (s *segmentAdapter) Dictionary(field string) (blugeseg.Dictionary, error) {
	dict, err := s.inner.Dictionary(field)
	if err != nil {
		return nil, err
	}
	return &dictionaryAdapter{inner: dict}, nil
}

func (s *segmentAdapter) VisitStoredFields(num uint64, visitor blugeseg.StoredFieldVisitor) error {
	return s.inner.VisitStoredFields(num, func(field string, typ byte, value []byte, pos []uint64) bool {
		return visitor(field, value)
	})
}

func (s *segmentAdapter) VisitStoredFieldsBatch(nums []uint64, visitor blugeseg.BatchStoredFieldVisitor) error {
	return s.inner.VisitStoredFieldsBatch(nums, func(num uint64, field string, typ byte, value []byte, pos []uint64) bool {
		return visitor(num, field, value)
	})
}

func (s *segmentAdapter) Count() uint64 {
	return s.inner.Count()
}

func (s *segmentAdapter) DocsMatchingTerms(terms []blugeseg.Term) (*roaring.Bitmap, error) {
	if len(terms) == 0 {
		return roaring.NewBitmap(), nil
	}
	for _, term := range terms {
		if term.Field() != blugeidx.IDFieldName {
			return s.docsMatchingFieldTerms(terms)
		}
	}
	ids := make([]string, len(terms))
	for pos, term := range terms {
		ids[pos] = string(term.Term())
	}
	return s.inner.DocNumbers(ids)
}

func (s *segmentAdapter) docsMatchingFieldTerms(terms []blugeseg.Term) (*roaring.Bitmap, error) {
	rv := roaring.NewBitmap()
	byField := make(map[string][]blugeseg.Term)
	for _, term := range terms {
		field := term.Field()
		byField[field] = append(byField[field], term)
	}
	for field, fieldTerms := range byField {
		dict, err := s.inner.Dictionary(field)
		if err != nil {
			return nil, err
		}
		var postings scorchseg.PostingsList
		for _, term := range fieldTerms {
			postings, err = dict.PostingsList(term.Term(), nil, postings)
			if err != nil {
				return nil, err
			}
			if err := unionPostings(rv, postings); err != nil {
				return nil, err
			}
		}
	}
	return rv, nil
}

func unionPostings(rv *roaring.Bitmap, postings scorchseg.PostingsList) error {
	if postings, ok := postings.(*zapxtext.PostingsList); ok {
		postings.OrInto(rv)
		return nil
	}
	itr := postings.Iterator(false, false, false, nil)
	for {
		next, err := itr.Next()
		if err != nil || next == nil {
			return err
		}
		rv.Add(uint32(next.Number()))
	}
}

func (s *segmentAdapter) Fields() []string {
	return s.inner.Fields()
}

func (s *segmentAdapter) CollectionStats(field string) (blugeseg.CollectionStats, error) {
	documentCount, sumTotalTermFrequency, ok := s.inner.FieldStats(field)
	if !ok {
		return &collectionStats{}, nil
	}
	cardinality, err := s.inner.DictionaryCardinality(field)
	if err != nil {
		return nil, err
	}
	return &collectionStats{
		totalDocCount:    s.inner.Count(),
		docCount:         documentCount,
		sumTotalTermFreq: sumTotalTermFrequency,
		uniqueTermCount:  uint64(cardinality),
	}, nil
}

func (s *segmentAdapter) Size() int {
	return s.inner.Size()
}

func (s *segmentAdapter) DocumentValueReader(fields []string) (blugeseg.DocumentValueReader, error) {
	return &documentValueReaderAdapter{inner: s.inner, fields: fields}, nil
}

func (s *segmentAdapter) WriteTo(w io.Writer, closeCh chan struct{}) (int64, error) {
	return s.inner.WriteTo(w)
}

func (s *segmentAdapter) Type() string {
	return Type
}

func (s *segmentAdapter) Version() uint32 {
	return Version
}

func (s *segmentAdapter) VectorPayload(field string) (blugeseg.VectorPayload, error) {
	return s.inner.VectorPayload(field)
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

func (c *collectionStats) Merge(other blugeseg.CollectionStats) {
	c.totalDocCount += other.TotalDocumentCount()
	c.docCount += other.DocumentCount()
	c.sumTotalTermFreq += other.SumTotalTermFrequency()
	if extended, ok := other.(blugeseg.UniqueTermStats); ok {
		c.uniqueTermCount += extended.UniqueTermCount()
	}
}

type dictionaryAdapter struct {
	inner scorchseg.TermDictionary
}

func (d *dictionaryAdapter) Contains(key []byte) (bool, error) {
	return d.inner.Contains(key)
}

func (d *dictionaryAdapter) Close() error {
	return nil
}

func (d *dictionaryAdapter) PostingsList(term []byte, except *roaring.Bitmap,
	prealloc blugeseg.PostingsList) (blugeseg.PostingsList, error) {
	postings, ok := prealloc.(*postingsListAdapter)
	if !ok {
		postings = &postingsListAdapter{}
	}
	inner, err := d.inner.PostingsList(term, except, postings.inner)
	if err != nil {
		return nil, err
	}
	postings.inner = inner
	return postings, nil
}

func (d *dictionaryAdapter) Iterator(a blugeseg.Automaton,
	startKeyInclusive, endKeyExclusive []byte) blugeseg.DictionaryIterator {
	return &dictionaryIteratorAdapter{
		inner: d.inner.AutomatonIterator(toScorchAutomaton(a), startKeyInclusive, endKeyExclusive),
	}
}

type dictionaryIteratorAdapter struct {
	inner scorchseg.DictionaryIterator
}

func (d *dictionaryIteratorAdapter) Next() (blugeseg.DictionaryEntry, error) {
	entry, err := d.inner.Next()
	if err != nil {
		return nil, err
	}
	if entry == nil {
		return nil, nil
	}
	return dictionaryEntry{term: entry.Term, count: entry.Count}, nil
}

func (d *dictionaryIteratorAdapter) Close() error {
	return nil
}

type dictionaryEntry struct {
	term  string
	count uint64
}

func (d dictionaryEntry) Term() string {
	return d.term
}

func (d dictionaryEntry) Count() uint64 {
	return d.count
}

type postingsListAdapter struct {
	inner scorchseg.PostingsList
}

func (p *postingsListAdapter) Iterator(includeFreq, includeNorm, includeLocations bool,
	prealloc blugeseg.PostingsIterator) (blugeseg.PostingsIterator, error) {
	itr, ok := prealloc.(*postingsIteratorAdapter)
	if !ok {
		itr = &postingsIteratorAdapter{}
	}
	inner := p.inner.Iterator(includeFreq, includeNorm, includeLocations, itr.inner)
	*itr = postingsIteratorAdapter{inner: inner.(*zapxtext.PostingsIterator)}
	// The new iterator already removed deleted rows. Capture its count
	// before a query can narrow the bitmap with ReplaceActual.
	if live := itr.inner.ActualBitmap(); live != nil {
		itr.count = live.GetCardinality()
	} else {
		// Singletons, empty lists and decoder errors may lack a bitmap.
		itr.count = p.inner.Count()
	}
	return itr, nil
}

func (p *postingsListAdapter) Size() int {
	return p.inner.Size()
}

func (p *postingsListAdapter) Count() uint64 {
	return p.inner.Count()
}

type postingsIteratorAdapter struct {
	inner   *zapxtext.PostingsIterator
	current postingAdapter
	count   uint64
}

func (p *postingsIteratorAdapter) Next() (blugeseg.Posting, error) {
	posting, err := p.inner.Next()
	if err != nil || posting == nil {
		return nil, err
	}
	p.current.inner = posting.(*zapxtext.Posting)
	p.current.hasNumber = false
	return &p.current, nil
}

func (p *postingsIteratorAdapter) NextBatch(dst []blugeseg.RawPosting) (int, error) {
	return p.inner.NextBatch(dst)
}

func (p *postingsIteratorAdapter) Advance(docNum uint64) (blugeseg.Posting, error) {
	posting, err := p.inner.Advance(docNum)
	if err != nil || posting == nil {
		return nil, err
	}
	p.current.inner = posting.(*zapxtext.Posting)
	p.current.hasNumber = false
	return &p.current, nil
}

func (p *postingsIteratorAdapter) Size() int {
	return p.inner.Size()
}

func (p *postingsIteratorAdapter) Empty() bool {
	return p.count == 0
}

func (p *postingsIteratorAdapter) Count() uint64 {
	return p.count
}

// LiveTermCount stays constant through advances and AND intersections.
func (p *postingsIteratorAdapter) LiveTermCount() uint64 { return p.count }

func (p *postingsIteratorAdapter) HasImpacts() bool {
	return p.inner.HasImpacts()
}

func (p *postingsIteratorAdapter) AdvanceShallow(docNum uint64) (
	uint64, []blugeseg.Impact, bool, error) {
	return p.inner.AdvanceShallow(docNum)
}

func (p *postingsIteratorAdapter) Close() error {
	return nil
}

func (p *postingsIteratorAdapter) ActualBitmap() *roaring.Bitmap {
	return p.inner.ActualBitmap()
}

func (p *postingsIteratorAdapter) DocNum1Hit() (uint64, bool) {
	return p.inner.DocNum1Hit()
}

func (p *postingsIteratorAdapter) ReplaceActual(actual *roaring.Bitmap) {
	p.inner.ReplaceActual(actual)
}

type postingAdapter struct {
	inner     *zapxtext.Posting
	number    uint64
	hasNumber bool
}

func (p *postingAdapter) Number() uint64 {
	if p.hasNumber {
		return p.number
	}
	return p.inner.Number()
}

func (p *postingAdapter) SetNumber(number uint64) {
	p.number = number
	p.hasNumber = true
}

func (p *postingAdapter) Frequency() int {
	return int(p.inner.Frequency())
}

func (p *postingAdapter) Norm() float64 {
	return p.inner.Norm()
}

func (p *postingAdapter) NormUint64() uint64 {
	return p.inner.NormUint64()
}

func (p *postingAdapter) Locations() []blugeseg.Location {
	innerLocs := p.inner.Locations()
	if len(innerLocs) == 0 {
		return nil
	}
	rv := make([]blugeseg.Location, len(innerLocs))
	for i, loc := range innerLocs {
		rv[i] = locationAdapter{inner: loc}
	}
	return rv
}

func (p *postingAdapter) Size() int {
	return p.inner.Size()
}

type locationAdapter struct {
	inner scorchseg.Location
}

func (l locationAdapter) Field() string {
	return l.inner.Field()
}

func (l locationAdapter) Start() int {
	return int(l.inner.Start())
}

func (l locationAdapter) End() int {
	return int(l.inner.End())
}

func (l locationAdapter) Pos() int {
	return int(l.inner.Pos())
}

func (l locationAdapter) Size() int {
	return l.inner.Size()
}

type documentValueReaderAdapter struct {
	inner  *zapxtext.SegmentBase
	fields []string
	state  scorchseg.DocVisitState
}

func (d *documentValueReaderAdapter) VisitDocumentValues(number uint64,
	visitor blugeseg.DocumentValueVisitor) error {
	state, err := d.inner.VisitDocValues(number, d.fields, func(field string, term []byte) {
		visitor(field, term)
	}, d.state)
	d.state = state
	return err
}

type merger struct {
	segments    []*zapxtext.SegmentBase
	drops       []*roaring.Bitmap
	documentMap [][]uint64
	options     blugeseg.BuildOptions
	bufferSize  int
}

func (m *merger) WriteTo(w io.Writer, closeCh chan struct{}) (int64, error) {
	docNums, bytesWritten, err := zapxtext.MergeToWriter(m.segments, m.drops, w,
		closeCh, m.options, m.bufferSize)
	if err != nil {
		return 0, err
	}
	m.documentMap = docNums
	return int64(bytesWritten), nil
}

func Merge(segments []blugeseg.Segment, drops []*roaring.Bitmap,
	mergeBufferSize int, options blugeseg.BuildOptions) blugeseg.Merger {
	zapSegments := make([]*zapxtext.SegmentBase, len(segments))
	for i, segment := range segments {
		zapSegments[i] = segment.(*segmentAdapter).inner
	}
	return &merger{
		segments:   zapSegments,
		drops:      drops,
		options:    options,
		bufferSize: mergeBufferSize,
	}
}

func (m *merger) DocumentNumbers() [][]uint64 {
	return m.documentMap
}

type automatonAdapter struct {
	inner blugeseg.Automaton
}

func (a automatonAdapter) Start() int {
	return a.inner.Start()
}

func (a automatonAdapter) IsMatch(state int) bool {
	return a.inner.IsMatch(state)
}

func (a automatonAdapter) CanMatch(state int) bool {
	return a.inner.CanMatch(state)
}

func (a automatonAdapter) WillAlwaysMatch(state int) bool {
	return a.inner.WillAlwaysMatch(state)
}

func (a automatonAdapter) Accept(state int, b byte) int {
	return a.inner.Accept(state, b)
}

func toScorchAutomaton(a blugeseg.Automaton) scorchseg.Automaton {
	if a == nil {
		return nil
	}
	if rv, ok := a.(scorchseg.Automaton); ok {
		return rv
	}
	return automatonAdapter{inner: a}
}
