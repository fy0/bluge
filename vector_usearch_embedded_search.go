package bluge

import (
	"cmp"
	"fmt"
	"runtime"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
)

func (e *embeddedUSearchVectorIndex) collectCandidates(segments []embeddedUSearchSegment,
	query []float32, k int, allowedIDs map[Identifier]struct{},
	allowedDocs []uint64) ([]embeddedVectorCandidate, error) {
	if len(segments) == 1 {
		return e.segmentCandidates(segments[0], query, k, allowedIDs, allowedDocs)
	}
	workers := min(len(segments), runtime.GOMAXPROCS(0))
	var candidates []embeddedVectorCandidate
	if workers <= 1 {
		for _, seg := range segments {
			found, err := e.segmentCandidates(seg, query, k, allowedIDs, allowedDocs)
			if err != nil {
				return nil, err
			}
			candidates = append(candidates, found...)
		}
		return candidates, nil
	}
	perSegment := make([][]embeddedVectorCandidate, len(segments))
	errs := make([]error, len(segments))
	var next atomic.Int64
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				idx := next.Add(1) - 1
				if idx >= int64(len(segments)) {
					return
				}
				perSegment[idx], errs[idx] = e.segmentCandidates(segments[idx], query, k, allowedIDs, allowedDocs)
			}
		}()
	}
	wg.Wait()
	for idx, found := range perSegment {
		if errs[idx] != nil {
			return nil, errs[idx]
		}
		candidates = append(candidates, found...)
	}
	return candidates, nil
}

func (e *embeddedUSearchVectorIndex) segmentCandidates(s embeddedUSearchSegment, query []float32, k int,
	allowedIDs map[Identifier]struct{}, allowedDocs []uint64) ([]embeddedVectorCandidate, error) {
	filtered := allowedDocs != nil || allowedIDs != nil
	var allowedKeys []uint64
	if filtered {
		keys, restrict := s.allowedKeys(allowedDocs)
		if allowedIDs != nil {
			var err error
			keys, err = e.allowedIDKeys(s, keys, restrict, allowedIDs)
			if err != nil {
				return nil, err
			}
		}
		if len(keys) == 0 {
			return nil, nil
		}
		allowedKeys = keys
	}
	if s.payload.Backend == embeddedFlatBackendName || s.payload.Backend == embeddedFlatSQ8BackendName {
		if len(query) != int(s.payload.Dimensions) {
			return nil, ErrVectorInvalidDimension
		}
		return s.searchFlat(query, k, allowedKeys, filtered), nil
	}
	return s.nativeCandidates(query, k, allowedKeys)
}

func (s embeddedUSearchSegment) nativeCandidates(query []float32, k int,
	allowedKeys []uint64) ([]embeddedVectorCandidate, error) {
	var keys []uint64
	var distances []float32
	var err error
	if allowedKeys == nil {
		keys, distances, err = s.searchLive(query, k)
	} else {
		keys, distances, err = s.searchAllowedKeys(query, k, allowedKeys)
	}
	if err != nil {
		return nil, err
	}
	similarity := VectorSimilarity(s.payload.Similarity)
	candidates := make([]embeddedVectorCandidate, 0, len(keys))
	for pos, key := range keys {
		if key == 0 || key > uint64(len(s.payload.DocIDs)) {
			return nil, fmt.Errorf("embedded vector key %d out of bounds", key)
		}
		localDoc := s.payload.DocIDs[key-1]
		if uint64(localDoc) >= s.documentCount {
			return nil, embeddedDocOutOfBounds(localDoc)
		}
		candidates = append(candidates, embeddedVectorCandidate{
			globalDoc: s.offset + uint64(localDoc),
			score:     usearchScore(similarity, float64(distances[pos])),
		})
	}
	return candidates, nil
}

func (s embeddedUSearchSegment) searchAllowedKeys(query []float32, k int,
	allowedKeys []uint64) ([]uint64, []float32, error) {
	count := len(s.payload.DocIDs)
	switch {
	case len(allowedKeys) == 0:
		return nil, nil, nil
	case len(allowedKeys) <= count/2:
		return searchUSearch(s.api, s.handle, query, k, allowedKeys)
	}
	excluded := complementSegmentKeys(count, allowedKeys)
	if len(excluded) == 0 {
		return searchUSearch(s.api, s.handle, query, k, nil)
	}
	return searchUSearchExcluded(s.api, s.handle, query, k, excluded)
}

func complementSegmentKeys(count int, included []uint64) []uint64 {
	var excluded []uint64
	if remaining := count - len(included); remaining > 0 {
		excluded = make([]uint64, 0, remaining)
	}
	next := uint64(1)
	for _, key := range included {
		if key < next {
			continue
		}
		for ; next < key; next++ {
			excluded = append(excluded, next)
		}
		next = key + 1
	}
	for ; next <= uint64(count); next++ {
		excluded = append(excluded, next)
	}
	return excluded
}

func (s embeddedUSearchSegment) searchLive(query []float32, k int) ([]uint64, []float32, error) {
	excluded := s.deletedKeys()
	count := len(s.payload.DocIDs)
	switch {
	case len(excluded) == count:
		return nil, nil, nil
	case len(excluded) == 0:
		return searchUSearch(s.api, s.handle, query, k, nil)
	case len(excluded) <= count/2:
		return searchUSearchExcluded(s.api, s.handle, query, k, excluded)
	}
	allowed := make([]uint64, 0, count-len(excluded))
	next := uint64(1)
	for _, skip := range excluded {
		for ; next < skip; next++ {
			allowed = append(allowed, next)
		}
		next = skip + 1
	}
	for ; next <= uint64(count); next++ {
		allowed = append(allowed, next)
	}
	return searchUSearch(s.api, s.handle, query, k, allowed)
}

type embeddedDocKey struct {
	doc uint32
	key uint32
}

func embeddedDocOrder(docIDs []uint32) []embeddedDocKey {
	if slices.IsSorted(docIDs) {
		return nil
	}
	order := make([]embeddedDocKey, len(docIDs))
	for pos, doc := range docIDs {
		order[pos] = embeddedDocKey{doc: doc, key: uint32(pos + 1)}
	}
	slices.SortFunc(order, func(first, second embeddedDocKey) int {
		if byDoc := cmp.Compare(first.doc, second.doc); byDoc != 0 {
			return byDoc
		}
		return cmp.Compare(first.key, second.key)
	})
	return order
}

func (s embeddedUSearchSegment) appendDocKeys(keys []uint64, doc uint32) []uint64 {
	if s.docOrder != nil {
		pos, _ := slices.BinarySearchFunc(s.docOrder, doc, func(entry embeddedDocKey, target uint32) int {
			return cmp.Compare(entry.doc, target)
		})
		for ; pos < len(s.docOrder) && s.docOrder[pos].doc == doc; pos++ {
			keys = append(keys, uint64(s.docOrder[pos].key))
		}
		return keys
	}
	docIDs := s.payload.DocIDs
	pos, _ := slices.BinarySearch(docIDs, doc)
	for ; pos < len(docIDs) && docIDs[pos] == doc; pos++ {
		keys = append(keys, uint64(pos+1))
	}
	return keys
}

func (s embeddedUSearchSegment) deletedKeys() []uint64 {
	if s.deleted == nil || s.deleted.IsEmpty() {
		return nil
	}
	docIDs := s.payload.DocIDs
	var keys []uint64
	if s.deleted.GetCardinality() < uint64(len(docIDs))/8 {
		iter := s.deleted.Iterator()
		for iter.HasNext() {
			keys = s.appendDocKeys(keys, iter.Next())
		}
		if s.docOrder != nil {
			slices.Sort(keys)
		}
		return keys
	}
	for pos, doc := range docIDs {
		if s.deleted.Contains(doc) {
			keys = append(keys, uint64(pos+1))
		}
	}
	return keys
}

func (s embeddedUSearchSegment) allowedKeys(allowedDocs []uint64) ([]uint64, bool) {
	if allowedDocs == nil {
		if s.deleted == nil || s.deleted.IsEmpty() {
			return nil, false
		}
		keys := make([]uint64, 0, len(s.payload.DocIDs))
		for pos, doc := range s.payload.DocIDs {
			if !s.deleted.Contains(doc) {
				keys = append(keys, uint64(pos+1))
			}
		}
		return keys, true
	}

	first := sort.Search(len(allowedDocs), func(pos int) bool {
		return allowedDocs[pos] >= s.offset
	})
	limit := s.offset + s.documentCount
	last := sort.Search(len(allowedDocs), func(pos int) bool {
		return allowedDocs[pos] >= limit
	})
	keys := make([]uint64, 0, last-first)
	for _, globalDoc := range allowedDocs[first:last] {
		localDoc := uint32(globalDoc - s.offset)
		if s.deleted == nil || !s.deleted.Contains(localDoc) {
			keys = s.appendDocKeys(keys, localDoc)
		}
	}
	if s.docOrder != nil {
		slices.Sort(keys)
		keys = slices.Compact(keys)
	}
	return keys, true
}

func (e *embeddedUSearchVectorIndex) allowedIDKeys(s embeddedUSearchSegment, keys []uint64,
	filtered bool, allowed map[Identifier]struct{}) ([]uint64, error) {
	if !filtered {
		keys = make([]uint64, len(s.payload.DocIDs))
		for pos := range keys {
			keys[pos] = uint64(pos + 1)
		}
	}
	numbers := make([]uint64, len(keys))
	for pos, key := range keys {
		numbers[pos] = s.offset + uint64(s.payload.DocIDs[key-1])
	}
	ids, err := e.documentIDs(numbers)
	if err != nil {
		return nil, err
	}
	selected := keys[:0]
	for pos, id := range ids {
		if _, ok := allowed[Identifier(id)]; ok {
			selected = append(selected, keys[pos])
		}
	}
	return selected, nil
}
