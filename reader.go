//  Copyright (c) 2020 The Bluge Authors.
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

package bluge

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"

	"github.com/fy0/bluge/index"

	segment "github.com/fy0/bluge/segment"

	"github.com/fy0/bluge/search"
)

type Reader struct {
	config           Config
	reader           *index.Snapshot
	vector           VectorIndex
	borrowedSnapshot bool

	closed atomic.Bool
}

func OpenReader(config Config) (*Reader, error) {
	backend, err := configuredSegmentVectorBackend(config.VectorBackend)
	if err != nil {
		return nil, err
	}
	rv := &Reader{
		config: config,
	}
	rv.reader, err = index.OpenReader(config.indexConfig)
	if err != nil {
		return nil, fmt.Errorf("error opening index: %w", err)
	}
	rv.vector, err = openVectorSnapshot(backend, rv.reader)
	if err != nil {
		_ = rv.reader.Close()
		return nil, err
	}

	return rv, nil
}

func (r *Reader) Count() (count uint64, err error) {
	return r.reader.Count()
}

func (r *Reader) Fields() (fields []string, err error) {
	return r.reader.Fields()
}

type StoredFieldVisitor func(field string, value []byte) bool

func (r *Reader) VisitStoredFields(number uint64, visitor StoredFieldVisitor) error {
	return r.reader.VisitStoredFields(number, segment.StoredFieldVisitor(visitor))
}

// BatchStoredFieldVisitor receives one stored value. Copy value to retain it beyond the callback.
type BatchStoredFieldVisitor func(number uint64, field string, value []byte) bool

// BatchStoredFieldByIDVisitor receives one stored value. Copy value to retain it beyond the callback.
type BatchStoredFieldByIDVisitor func(id Identifier, field string, value []byte) bool

// VisitStoredFieldsBatch visits fields in segment and block order, not input order.
// Stored virtual fields are visited first within each segment.
// Returning false skips only the current document's remaining fields.
func (r *Reader) VisitStoredFieldsBatch(numbers []uint64, visitor BatchStoredFieldVisitor) error {
	return r.reader.VisitStoredFieldsBatch(numbers, segment.BatchStoredFieldVisitor(visitor))
}

// VisitStoredFieldsByIDs visits fields in segment and block order, not input order.
// Missing or deleted IDs are skipped. Returning false skips only the current document's remaining fields.
func (r *Reader) VisitStoredFieldsByIDs(ids []Identifier, visitor BatchStoredFieldByIDVisitor) error {
	if len(ids) == 0 {
		return nil
	}
	keys := make([]string, len(ids))
	for pos, id := range ids {
		keys[pos] = string(id)
	}
	found, err := r.reader.DocNumbersByIDs(keys)
	if err != nil {
		return err
	}
	numbers := make([]uint64, 0, len(found))
	byNumber := make(map[uint64][]Identifier, len(found))
	for id, number := range found {
		if len(byNumber[number]) == 0 {
			numbers = append(numbers, number)
		}
		byNumber[number] = append(byNumber[number], Identifier(id))
	}
	return r.VisitStoredFieldsBatch(numbers, func(number uint64, field string, value []byte) bool {
		ids := byNumber[number]
		remaining := slices.DeleteFunc(ids, func(id Identifier) bool { return !visitor(id, field, value) })
		if len(remaining) != len(ids) {
			byNumber[number] = remaining
		}
		return len(remaining) > 0
	})
}

func (r *Reader) Search(ctx context.Context, req SearchRequest) (search.DocumentMatchIterator, error) {
	collector := req.Collector()
	searcher, err := req.Searcher(r.reader, r.config)
	if err != nil {
		return nil, err
	}

	memNeeded := memNeededForSearch(searcher, collector)
	if r.config.SearchStartFunc != nil {
		err = r.config.SearchStartFunc(memNeeded)
	}
	if err != nil {
		_ = searcher.Close()
		return nil, err
	}
	if r.config.SearchEndFunc != nil {
		defer r.config.SearchEndFunc(memNeeded)
	}

	var dmItr search.DocumentMatchIterator
	dmItr, err = collector.Collect(ctx, req.Aggregations(), searcher)
	if err != nil {
		return nil, err
	}

	return dmItr, nil
}

func (r *Reader) VectorSearch(ctx context.Context, field string, query []float32,
	k int, filter Query) ([]VectorHit, error) {
	if err := validateVectorQuery(query, k); err != nil {
		return nil, err
	}
	return r.vectorSearch(ctx, field, query, k, filter)
}

func (r *Reader) vectorSearch(ctx context.Context, field string, query []float32,
	k int, filter Query) ([]VectorHit, error) {
	if r.vector == nil {
		return nil, ErrVectorUnsupported
	}
	if filter == nil {
		if _, ok := r.vector.(VectorCandidateSearcher); ok {
			return searchVectorCandidates(r.vector, field, query, k, nil)
		}
		return r.vector.Search(field, query, k, nil)
	}
	if candidateSearcher, ok := r.vector.(vectorDocumentCandidateSearcher); ok {
		allowed, err := r.vectorFilterDocumentNumbers(ctx, filter)
		if err != nil {
			return nil, err
		}
		return candidateSearcher.searchDocumentCandidates(field, query, k, allowed)
	}
	if _, ok := r.vector.(VectorCandidateSearcher); ok {
		allowed, err := r.vectorFilterIDs(ctx, filter)
		if err != nil {
			return nil, err
		}
		return searchVectorCandidates(r.vector, field, query, k, allowed)
	}
	return r.vector.Search(field, query, k, filter)
}

func (r *Reader) vectorFilterDocumentNumbers(ctx context.Context, filter Query) ([]uint64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	iterator, err := r.Search(ctx, NewAllMatches(filter).SetScore(scoreNone))
	if err != nil {
		return nil, err
	}
	allowed := make([]uint64, 0)
	for {
		match, err := iterator.Next()
		if err != nil {
			return nil, err
		}
		if match == nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			slices.Sort(allowed)
			return allowed, nil
		}
		allowed = append(allowed, match.Number)
	}
}

func (r *Reader) vectorFilterIDs(ctx context.Context, filter Query) (map[Identifier]struct{}, error) {
	numbers, err := r.vectorFilterDocumentNumbers(ctx, filter)
	if err != nil {
		return nil, err
	}
	ids, err := r.reader.DocumentIDs(numbers)
	if err != nil {
		return nil, err
	}
	allowed := make(map[Identifier]struct{}, len(ids))
	for _, id := range ids {
		allowed[Identifier(id)] = struct{}{}
	}
	return allowed, nil
}

func (r *Reader) DictionaryIterator(field string, automaton segment.Automaton, start, end []byte) (segment.DictionaryIterator, error) {
	return r.reader.DictionaryIterator(field, automaton, start, end)
}

func (r *Reader) Backup(path string, cancel chan struct{}) error {
	dir := index.NewFileSystemDirectory(path)
	return r.reader.Backup(dir, cancel)
}

func (r *Reader) Close() error {
	if r.closed.Swap(true) {
		return nil
	}
	if r.borrowedSnapshot {
		return closeVectorIndex(r.vector)
	}
	return errors.Join(closeVectorIndex(r.vector), r.reader.Close())
}

func (r *Reader) vectorView(vector VectorIndex) *Reader {
	return &Reader{config: r.config, reader: r.reader, vector: vector, borrowedSnapshot: true}
}

type vectorPreparedCandidateSearcher interface {
	prepareCandidateFilter(allowedIDs map[Identifier]struct{}) any
	searchPreparedCandidates(field string, query []float32, k int, prepared any) ([]VectorHit, error)
}

// A prepared filter borrows one reader snapshot; nil and empty candidate sets differ.
type PreparedVectorFilter struct {
	reader     *Reader
	docs       []uint64
	allowedIDs map[Identifier]struct{}
	prepared   any
	closed     atomic.Bool
}

func (r *Reader) PrepareVectorFilter(ctx context.Context, filter Query) (*PreparedVectorFilter, error) {
	if r.closed.Load() {
		return nil, fmt.Errorf("%w: reader is closed", ErrVectorPreparedFilter)
	}
	if filter == nil {
		return &PreparedVectorFilter{reader: r}, nil
	}
	if r.vector == nil {
		return nil, ErrVectorUnsupported
	}
	if _, ok := r.vector.(vectorDocumentCandidateSearcher); ok {
		docs, err := r.vectorFilterDocumentNumbers(ctx, filter)
		if err != nil {
			return nil, err
		}
		return &PreparedVectorFilter{reader: r, docs: docs}, nil
	}
	if searcher, ok := r.vector.(vectorPreparedCandidateSearcher); ok {
		allowed, err := r.vectorFilterIDs(ctx, filter)
		if err != nil {
			return nil, err
		}
		return &PreparedVectorFilter{reader: r, prepared: searcher.prepareCandidateFilter(allowed)}, nil
	}
	if _, ok := r.vector.(VectorCandidateSearcher); ok {
		allowed, err := r.vectorFilterIDs(ctx, filter)
		if err != nil {
			return nil, err
		}
		return &PreparedVectorFilter{reader: r, allowedIDs: allowed}, nil
	}
	return nil, ErrVectorFilterUnsupported
}

func (f *PreparedVectorFilter) Close() error {
	f.closed.Store(true)
	return nil
}

func (f *PreparedVectorFilter) validFor(r *Reader) error {
	if f == nil {
		return fmt.Errorf("%w: filter is nil", ErrVectorPreparedFilter)
	}
	if f.closed.Load() {
		return fmt.Errorf("%w: filter is closed", ErrVectorPreparedFilter)
	}
	if f.reader != r {
		return fmt.Errorf("%w: filter was prepared by a different reader", ErrVectorPreparedFilter)
	}
	if r.closed.Load() {
		return fmt.Errorf("%w: reader is closed", ErrVectorPreparedFilter)
	}
	return nil
}

func (r *Reader) VectorSearchPrepared(ctx context.Context, field string, query []float32,
	k int, prepared *PreparedVectorFilter) ([]VectorHit, error) {
	if err := validateVectorQuery(query, k); err != nil {
		return nil, err
	}
	if err := prepared.validFor(r); err != nil {
		return nil, err
	}
	if r.vector == nil {
		return nil, ErrVectorUnsupported
	}
	if prepared.docs != nil {
		if candidateSearcher, ok := r.vector.(vectorDocumentCandidateSearcher); ok {
			return candidateSearcher.searchDocumentCandidates(field, query, k, prepared.docs)
		}
	}
	if prepared.prepared != nil {
		if searcher, ok := r.vector.(vectorPreparedCandidateSearcher); ok {
			return searcher.searchPreparedCandidates(field, query, k, prepared.prepared)
		}
	}
	if prepared.allowedIDs != nil {
		if _, ok := r.vector.(VectorCandidateSearcher); ok {
			return searchVectorCandidates(r.vector, field, query, k, prepared.allowedIDs)
		}
	}
	if prepared.docs == nil && prepared.allowedIDs == nil && prepared.prepared == nil {
		return r.vectorSearch(ctx, field, query, k, nil)
	}
	return nil, fmt.Errorf("%w: filter was prepared for a different vector backend",
		ErrVectorPreparedFilter)
}
