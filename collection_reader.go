// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package bluge

import (
	"container/heap"
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/fy0/bluge/index/lock"
	"github.com/fy0/bluge/search"
)

// Search iterators borrow this reader and must be consumed before Close.
type CollectionReader struct {
	mu        sync.RWMutex
	cacheMu   sync.Mutex
	config    CollectionConfig
	text      *Reader
	spaces    map[string]collectionSpace
	views     map[string]*Reader
	snapshots map[string]*collectionSpaceSnapshot
	revisions map[Identifier]string
	ids       []Identifier
	closed    bool
	leases    []lock.LockedFile
}

type collectionSpaceSnapshot struct {
	base  *collectionVectorMetadata
	delta map[Identifier]VectorRecord
}

func (s *collectionSpaceSnapshot) revision(id Identifier) string {
	if rec, ok := s.delta[id]; ok {
		return rec.Revision
	}
	return s.base.Revisions[id]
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
		return nil, errors.Join(err, text.Close())
	}
	copySpaces := make(map[string]collectionSpace, len(spaces))
	for id, space := range spaces {
		copySpaces[id] = space
	}
	return &CollectionReader{config: config, text: text, spaces: copySpaces,
		views: make(map[string]*Reader), snapshots: make(map[string]*collectionSpaceSnapshot),
		leases: leases}, nil
}

func collectionRevisions(ctx context.Context, text *Reader) (map[Identifier]string, error) {
	iterator, err := text.reader.PostingsIterator(nil, "", false, false, false)
	if err != nil {
		return nil, err
	}
	defer iterator.Close()
	revisions := make(map[Identifier]string, iterator.Count())
	for {
		if err := collectionContextError(ctx); err != nil {
			return nil, err
		}
		match, err := iterator.Next()
		if err != nil {
			return nil, err
		}
		if match == nil {
			return revisions, nil
		}
		var id Identifier
		var revision string
		err = text.VisitStoredFields(match.Number(), func(name string, value []byte) bool {
			switch name {
			case _idField:
				id = Identifier(value)
			case collectionRevisionField:
				revision = string(value)
			}
			return id == "" || revision == ""
		})
		if err != nil {
			return nil, err
		}
		if id == "" || revision == "" {
			return nil, fmt.Errorf("%w: missing document identity or revision", ErrCollectionCorrupt)
		}
		revisions[id] = revision
	}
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

// vectorReader is called with the lifetime read lock held. Cache construction is
// serialized independently so subsequent searches on different spaces can run together.
func (r *CollectionReader) vectorReader(ctx context.Context, spaceID string) (*Reader, error) {
	if err := collectionContextError(ctx); err != nil {
		return nil, err
	}
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	if view := r.views[spaceID]; view != nil {
		return view, nil
	}
	snapshot, err := r.vectorSnapshot(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	var raw VectorIndex
	m := snapshot.base
	if len(m.Revisions) != 0 || m.IndexSize != 0 {
		raw, err = openCollectionVectors(r.config, r.spaces[spaceID], m, "")
		if err != nil {
			return nil, err
		}
	}
	deltaLive := make(map[Identifier][]float32)
	deltaIDs := make(map[Identifier]struct{}, len(snapshot.delta))
	for id, record := range snapshot.delta {
		deltaIDs[id] = struct{}{}
		if r.revisions[id] == record.Revision {
			deltaLive[id] = record.Vector
		}
	}
	allowed, excluded := collectionRevisionFilter(m.Revisions, r.revisions, deltaIDs)
	view := r.text.vectorView(&collectionVectorView{spec: m.Spec, raw: raw, allowed: allowed, excluded: excluded, deltaLive: deltaLive})
	r.views[spaceID] = view
	return view, nil
}

func collectionRevisionFilter(stored, current map[Identifier]string,
	overrides map[Identifier]struct{}) (allowed, excluded map[Identifier]struct{}) {
	isLive := func(id Identifier, revision string) bool {
		_, covered := overrides[id]
		return !covered && current[id] == revision
	}
	stale := 0
	for id, revision := range stored {
		if !isLive(id, revision) {
			stale++
		}
	}
	if stale == 0 {
		return nil, nil
	}
	live := len(stored) - stale
	if stale < live {
		excluded = make(map[Identifier]struct{}, stale)
		for id, revision := range stored {
			if !isLive(id, revision) {
				excluded[id] = struct{}{}
			}
		}
		return nil, excluded
	}
	allowed = make(map[Identifier]struct{}, live)
	for id, revision := range stored {
		if isLive(id, revision) {
			allowed[id] = struct{}{}
		}
	}
	return allowed, nil
}

func (r *CollectionReader) vectorSnapshot(ctx context.Context, spaceID string) (*collectionSpaceSnapshot, error) {
	space, ok := r.spaces[spaceID]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrVectorSpaceNotFound, spaceID)
	}
	if r.revisions == nil {
		var err error
		r.revisions, err = collectionRevisions(ctx, r.text)
		if err != nil {
			return nil, err
		}
	}
	if snapshot := r.snapshots[spaceID]; snapshot != nil {
		return snapshot, nil
	}
	m, err := loadCollectionVectorMetadata(r.config, space)
	if err != nil {
		return nil, err
	}
	delta, err := readCollectionDelta(collectionSpacePath(r.config.Path, spaceID), space)
	if err != nil {
		return nil, err
	}
	snapshot := &collectionSpaceSnapshot{base: m, delta: delta}
	r.snapshots[spaceID] = snapshot
	return snapshot, nil
}

// Pagination is bound to this reader's revision snapshot.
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
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	snapshot, err := r.vectorSnapshot(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	if r.ids == nil {
		r.ids = make([]Identifier, 0, len(r.revisions))
		for id := range r.revisions {
			r.ids = append(r.ids, id)
		}
		sort.Slice(r.ids, func(i, j int) bool { return r.ids[i] < r.ids[j] })
	}
	result := make([]DocumentRevision, 0)
	start := sort.Search(len(r.ids), func(i int) bool { return r.ids[i] > after })
	for _, id := range r.ids[start:] {
		if err := collectionContextError(ctx); err != nil {
			return nil, err
		}
		if snapshot.revision(id) != r.revisions[id] {
			result = append(result, DocumentRevision{ID: id, Revision: r.revisions[id]})
			if len(result) == limit {
				break
			}
		}
	}
	return result, nil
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
	var status VectorSpaceStatus
	if r.closed {
		return status, ErrCollectionClosed
	}
	if err := collectionContextError(ctx); err != nil {
		return status, err
	}
	r.cacheMu.Lock()
	defer r.cacheMu.Unlock()
	snapshot, err := r.vectorSnapshot(ctx, spaceID)
	if err != nil {
		return status, err
	}
	status.Spec, status.Generation, status.Documents = snapshot.base.Spec, snapshot.base.Generation, len(r.revisions)
	for id, revision := range snapshot.base.Revisions {
		if _, covered := snapshot.delta[id]; !covered {
			status.countVector(r.revisions[id] == revision)
		}
	}
	for id, record := range snapshot.delta {
		status.countVector(r.revisions[id] == record.Revision)
	}
	status.PendingVectors = status.Documents - status.ValidVectors
	return status, nil
}

func (s *VectorSpaceStatus) countVector(live bool) {
	if live {
		s.ValidVectors++
	} else {
		s.StaleVectors++
	}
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
	raw       VectorIndex
	allowed   map[Identifier]struct{}
	excluded  map[Identifier]struct{}
	deltaLive map[Identifier][]float32
}

type vectorExclusionSearcher interface {
	searchVectorExcluded(field string, query []float32, k int, excluded map[Identifier]struct{}) ([]VectorHit, error)
}

func (v *collectionVectorView) Close() error { return closeVectorIndex(v.raw) }

func (v *collectionVectorView) Search(field string, query []float32, k int, filter Query) ([]VectorHit, error) {
	if filter != nil {
		return nil, ErrVectorFilterUnsupported
	}
	return v.SearchCandidates(field, query, k, nil)
}

func (v *collectionVectorView) SearchCandidates(field string, query []float32, k int,
	candidates map[Identifier]struct{}) ([]VectorHit, error) {
	if err := validateVectorQuery(query, k); err != nil {
		return nil, err
	}
	return v.searchVectorCandidates(field, query, k, candidates)
}

func (v *collectionVectorView) searchVectorCandidates(field string, query []float32, k int,
	candidates map[Identifier]struct{}) ([]VectorHit, error) {
	if field != v.spec.Field {
		return nil, ErrVectorFieldNotFound
	}
	if len(query) != v.spec.Dims {
		return nil, ErrVectorInvalidDimension
	}
	if len(v.deltaLive) == 0 {
		return v.searchBase(field, query, k, candidates)
	}
	base, err := v.searchBase(field, query, k, candidates)
	if err != nil {
		return nil, err
	}
	hits := append(base, v.searchDelta(query, k, candidates)...)
	sort.Slice(hits, func(first, second int) bool {
		return betterFlatVectorHit(hits[first], hits[second])
	})
	return hits[:min(len(hits), k)], nil
}

func (v *collectionVectorView) searchBase(field string, query []float32, k int,
	candidates map[Identifier]struct{}) ([]VectorHit, error) {
	if v.raw == nil || (v.allowed != nil && len(v.allowed) == 0) {
		return []VectorHit{}, nil
	}
	if v.excluded != nil && candidates == nil {
		return v.raw.(vectorExclusionSearcher).searchVectorExcluded(field, query, k, v.excluded)
	}
	return searchVectorCandidates(v.raw, field, query, k, v.liveCandidates(candidates))
}

func (v *collectionVectorView) searchDelta(query []float32, k int, candidates map[Identifier]struct{}) []VectorHit {
	hits := make(flatVectorHitHeap, 0, min(k, len(v.deltaLive)))
	for id, vector := range v.deltaLive {
		if _, ok := candidates[id]; candidates != nil && !ok {
			continue
		}
		hit := VectorHit{ID: id, Score: vectorScore(v.spec.Similarity, query, vector)}
		if len(hits) < k {
			heap.Push(&hits, hit)
		} else if betterFlatVectorHit(hit, hits[0]) {
			hits[0] = hit
			heap.Fix(&hits, 0)
		}
	}
	return hits
}

func (v *collectionVectorView) liveCandidates(candidates map[Identifier]struct{}) map[Identifier]struct{} {
	if candidates == nil {
		return v.allowed
	}
	if v.allowed == nil && v.excluded == nil {
		return candidates
	}
	allowed := make(map[Identifier]struct{})
	for id := range candidates {
		_, live := v.allowed[id]
		_, stale := v.excluded[id]
		if (v.allowed == nil || live) && !stale {
			allowed[id] = struct{}{}
		}
	}
	return allowed
}
