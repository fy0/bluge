// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package bluge

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/RoaringBitmap/roaring/v2"

	"github.com/fy0/bluge/index/lock"
	"github.com/fy0/bluge/search"
	"github.com/fy0/bluge/segment"
)

// Search iterators borrow this reader and must be consumed before Close.
type CollectionReader struct {
	mu      sync.RWMutex
	cacheMu sync.Mutex
	config  CollectionConfig
	text    *Reader
	spaces  map[string]collectionSpace
	views   map[string]*Reader
	metas   map[string]*collectionSpaceMeta
	closed  bool
	leases  []lock.LockedFile
}

func OpenCollectionReader(config CollectionConfig, spaceIDs ...string) (*CollectionReader, error) {
	config, err := config.normalized()
	if err != nil {
		return nil, err
	}
	gate, err := lockCollectionCoordinator(context.Background(), config.Path)
	if err != nil {
		return nil, err
	}
	defer gate.Close()
	manifest, err := loadCollectionManifest(config, false)
	if err != nil {
		return nil, err
	}
	spaces, err := loadCollectionSpaces(config.Path, manifest.CorpusID, spaceIDs...)
	if err != nil {
		return nil, err
	}
	r, err := OpenReader(config.TextConfig)
	if err != nil {
		return nil, err
	}
	return newCollectionReader(config, r, spaces)
}

func newCollectionReader(config CollectionConfig, text *Reader,
	spaces map[string]collectionSpace) (*CollectionReader, error) {
	leases, err := pinCollectionSpaces(config, spaces)
	if err != nil {
		return nil, errors.Join(err, text.Close(), closeCollectionLeases(leases))
	}
	copySpaces := make(map[string]collectionSpace, len(spaces))
	for id, space := range spaces {
		copySpaces[id] = space
	}
	return &CollectionReader{config: config, text: text, spaces: copySpaces,
		views: make(map[string]*Reader), metas: make(map[string]*collectionSpaceMeta),
		leases: leases}, nil
}

func (r *CollectionReader) Search(ctx context.Context, request SearchRequest) (search.DocumentMatchIterator, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		return nil, ErrCollectionClosed
	}
	return r.text.Search(ctx, request)
}

func (r *CollectionReader) Count() (uint64, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		return 0, ErrCollectionClosed
	}
	return r.text.Count()
}

func (r *CollectionReader) VisitStoredFields(number uint64, visitor StoredFieldVisitor) error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		return ErrCollectionClosed
	}
	return r.text.VisitStoredFields(number, visitor)
}

func (r *CollectionReader) VectorSpaces() ([]VectorSpaceSpec, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		return nil, ErrCollectionClosed
	}
	return sortedCollectionSpecs(r.spaces), nil
}

func (r *CollectionReader) SearchVectorRequest(ctx context.Context, spaceID string, request *VectorSearchRequest) ([]VectorHit, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		return nil, ErrCollectionClosed
	}
	view, err := r.vectorReader(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	return view.SearchVectorRequest(ctx, request)
}

func (r *CollectionReader) HybridSearch(ctx context.Context, spaceID string, request *HybridSearchRequest) ([]HybridHit, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		return nil, ErrCollectionClosed
	}
	if request == nil || request.Vector == nil {
		return r.text.HybridSearch(ctx, request)
	}
	view, err := r.vectorReader(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	return view.HybridSearch(ctx, request)
}

func (r *CollectionReader) PrepareVectorFilter(ctx context.Context, spaceID string, filter Query) (*PreparedVectorFilter, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		return nil, ErrCollectionClosed
	}
	view, err := r.vectorReader(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	return view.PrepareVectorFilter(ctx, filter)
}

func (r *CollectionReader) VectorSearchPrepared(ctx context.Context, spaceID, field string, query []float32,
	k int, filter *PreparedVectorFilter) ([]VectorHit, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		return nil, ErrCollectionClosed
	}
	view, err := r.vectorReader(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	return view.VectorSearchPrepared(ctx, field, query, k, filter)
}

func (r *CollectionReader) vectorReader(ctx context.Context, spaceID string) (_ *Reader, retErr error) {
	if err := collectionContextError(ctx); err != nil {
		return nil, err
	}
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	if view := r.views[spaceID]; view != nil {
		return view, nil
	}
	cached := r.metas[spaceID] != nil
	space, meta, err := r.spaceMetaLocked(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	if !cached {
		defer func() {
			if retErr != nil {
				delete(r.metas, spaceID)
				retErr = errors.Join(retErr, meta.Close())
			}
		}()
	}
	state, err := reconcileCollectionSpace(ctx, r.text, space, meta, nil)
	if err != nil {
		return nil, err
	}
	v := &collectionVectorView{spec: space.Spec, stale: state.stale, deltaLive: state.deltaLive}
	for pos, ref := range space.active().Parts {
		if err := collectionContextError(ctx); err != nil {
			return nil, errors.Join(err, v.Close())
		}
		part, err := openCollectionPart(r.config, space, ref, meta.parts[pos])
		if err != nil {
			return nil, errors.Join(err, v.Close())
		}
		v.parts = append(v.parts, part)
	}
	view := r.text.vectorView(v)
	r.views[spaceID] = view
	return view, nil
}

func (r *CollectionReader) spaceMeta(ctx context.Context, spaceID string) (collectionSpace, *collectionSpaceMeta, error) {
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	return r.spaceMetaLocked(ctx, spaceID)
}

func (r *CollectionReader) spaceMetaLocked(ctx context.Context, spaceID string) (collectionSpace, *collectionSpaceMeta, error) {
	space, ok := r.spaces[spaceID]
	if !ok {
		return space, nil, fmt.Errorf("%w: %q", ErrVectorSpaceNotFound, spaceID)
	}
	if meta := r.metas[spaceID]; meta != nil {
		return space, meta, nil
	}
	meta, err := openCollectionSpaceMeta(ctx, collectionSpacePath(r.config.Path, spaceID), space)
	if err == nil {
		r.metas[spaceID] = meta
	}
	return space, meta, err
}

// Pagination is bound to this reader's text snapshot.
func (r *CollectionReader) PendingVectors(ctx context.Context, spaceID string, after Identifier, limit int) ([]DocumentRevision, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		return nil, ErrCollectionClosed
	}
	if limit <= 0 {
		return nil, errors.New("pending vector page size must be positive")
	}
	if err := collectionContextError(ctx); err != nil {
		return nil, err
	}
	_, meta, err := r.spaceMeta(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	return pendingCollectionVectors(ctx, r.text, meta, after, limit)
}

func pendingCollectionVectors(ctx context.Context, text *Reader, meta *collectionSpaceMeta,
	after Identifier, limit int) (_ []DocumentRevision, retErr error) {
	var start []byte
	if after != "" {
		start = []byte(after)
	}
	iter, err := text.reader.DictionaryIterator(_idField, nil, start, nil)
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, iter.Close()) }()
	result := make([]DocumentRevision, 0, min(limit, collectionRevisionBatchSize))
	var ids [collectionRevisionBatchSize]string
	for len(result) < limit {
		batch, err := collectionDictionaryBatch(ctx, iter, after, ids[:0])
		if err != nil {
			return nil, err
		}
		if len(batch) == 0 {
			break
		}
		if err := visitCollectionRevisions(ctx, text, batch, func(pos int, revision []byte) bool {
			id := batch[pos]
			if revision != nil && !meta.matches(id, revision) {
				result = append(result, DocumentRevision{ID: Identifier(id), Revision: string(revision)})
			}
			return len(result) < limit
		}); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func collectionDictionaryBatch(ctx context.Context, iter segment.DictionaryIterator, after Identifier, ids []string) ([]string, error) {
	for len(ids) < cap(ids) {
		if err := collectionContextError(ctx); err != nil {
			return nil, err
		}
		entry, err := iter.Next()
		if err != nil {
			return nil, err
		}
		if entry == nil {
			break
		}
		if id := entry.Term(); Identifier(id) > after {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

type VectorSpaceStatus struct {
	Spec           VectorSpaceSpec
	Generation     uint64
	Documents      int
	ValidVectors   int
	PendingVectors int
	StaleVectors   int
}

func (r *CollectionReader) VectorStatus(ctx context.Context, spaceID string) (VectorSpaceStatus, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.closed {
		return VectorSpaceStatus{}, ErrCollectionClosed
	}
	if err := collectionContextError(ctx); err != nil {
		return VectorSpaceStatus{}, err
	}
	space, meta, err := r.spaceMeta(ctx, spaceID)
	if err != nil {
		return VectorSpaceStatus{}, err
	}
	state, err := reconcileCollectionSpace(ctx, r.text, space, meta, nil)
	if err != nil {
		return VectorSpaceStatus{}, err
	}
	return state.status, nil
}

func (r *CollectionReader) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	var err error
	for _, view := range r.views {
		err = errors.Join(err, view.Close())
	}
	for _, meta := range r.metas {
		err = errors.Join(err, meta.Close())
	}
	r.views, r.metas = nil, nil
	return errors.Join(err, r.text.Close(), closeCollectionLeases(r.leases))
}

func collectionContextError(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

type collectionVectorView struct {
	spec      VectorSpaceSpec
	parts     []*collectionPart
	stale     []*roaring.Bitmap
	deltaLive map[Identifier][]float32
}

func (v *collectionVectorView) Close() error {
	var err error
	for _, part := range v.parts {
		err = errors.Join(err, part.Close())
	}
	v.parts, v.stale, v.deltaLive = nil, nil, nil
	return err
}

func (v *collectionVectorView) Search(field string, query []float32, k int, filter Query) ([]VectorHit, error) {
	if filter != nil {
		return nil, ErrVectorFilterUnsupported
	}
	return v.SearchCandidates(field, query, k, nil)
}

func (v *collectionVectorView) SearchCandidates(field string, query []float32, k int,
	candidates map[Identifier]struct{}) ([]VectorHit, error) {
	if err := v.validateSearch(field, query, k); err != nil {
		return nil, err
	}
	hits, err := v.searchParts(k, func(pos int, part *collectionPart) ([]VectorHit, error) {
		plan := part.prepareFilter(v.stale[pos], candidates)
		return part.searchPrepared(query, k, plan)
	})
	if err != nil {
		return nil, err
	}
	for id, vector := range v.deltaLive {
		if _, ok := candidates[id]; candidates == nil || ok {
			hits.add(VectorHit{ID: id, Score: vectorScore(v.spec.Similarity, query, vector)}, k)
		}
	}
	return sortCollectionHits(hits), nil
}

type collectionPreparedFilter struct {
	parts        []collectionPreparedPartFilter
	deltaIDs     []Identifier
	deltaVectors [][]float32
}

func (v *collectionVectorView) prepareCandidateFilter(allowedIDs map[Identifier]struct{}) any {
	plan := collectionPreparedFilter{parts: make([]collectionPreparedPartFilter, len(v.parts))}
	if len(allowedIDs) == 0 {
		return plan
	}
	for pos, part := range v.parts {
		plan.parts[pos] = part.prepareFilter(v.stale[pos], allowedIDs)
	}
	for id, vector := range v.deltaLive {
		if _, ok := allowedIDs[id]; ok {
			plan.deltaIDs = append(plan.deltaIDs, id)
			plan.deltaVectors = append(plan.deltaVectors, vector)
		}
	}
	return plan
}

func (v *collectionVectorView) searchPreparedCandidates(field string, query []float32, k int, prepared any) ([]VectorHit, error) {
	if err := v.validateSearch(field, query, k); err != nil {
		return nil, err
	}
	plan := prepared.(collectionPreparedFilter)
	hits, err := v.searchParts(k, func(pos int, part *collectionPart) ([]VectorHit, error) {
		return part.searchPrepared(query, k, plan.parts[pos])
	})
	if err != nil {
		return nil, err
	}
	for pos, id := range plan.deltaIDs {
		hits.add(VectorHit{ID: id, Score: vectorScore(v.spec.Similarity, query, plan.deltaVectors[pos])}, k)
	}
	return sortCollectionHits(hits), nil
}

func (v *collectionVectorView) validateSearch(field string, query []float32, k int) error {
	if err := validateVectorQuery(query, k); err != nil {
		return err
	}
	if field != v.spec.Field {
		return ErrVectorFieldNotFound
	}
	if len(query) != v.spec.Dims {
		return ErrVectorInvalidDimension
	}
	return nil
}

func (v *collectionVectorView) searchParts(k int,
	searchPart func(int, *collectionPart) ([]VectorHit, error)) (flatVectorHitHeap, error) {
	hits := make(flatVectorHitHeap, 0)
	workers := min(len(v.parts), runtime.GOMAXPROCS(0))
	if workers <= 1 {
		for pos, part := range v.parts {
			matches, err := searchPart(pos, part)
			if err != nil {
				return nil, err
			}
			for _, hit := range matches {
				hits.add(hit, k)
			}
		}
		return hits, nil
	}
	perPart := make([][]VectorHit, len(v.parts))
	errs := make([]error, len(v.parts))
	var next atomic.Int64
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				pos := int(next.Add(1) - 1)
				if pos >= len(v.parts) {
					return
				}
				perPart[pos], errs[pos] = searchPart(pos, v.parts[pos])
			}
		}()
	}
	wg.Wait()
	for pos, matches := range perPart {
		if errs[pos] != nil {
			return nil, errs[pos]
		}
		for _, hit := range matches {
			hits.add(hit, k)
		}
	}
	return hits, nil
}

func sortCollectionHits(hits flatVectorHitHeap) []VectorHit {
	sort.Slice(hits, func(left, right int) bool { return betterFlatVectorHit(hits[left], hits[right]) })
	return hits
}
