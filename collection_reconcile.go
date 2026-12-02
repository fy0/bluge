package bluge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/bits"
	"unsafe"

	"github.com/RoaringBitmap/roaring/v2"
)

const (
	collectionRevisionBatchSize = 64
	collectionDeltaPointLimit   = 4096
)

type collectionSpaceMeta struct {
	parts []*collectionPartMeta
	delta map[Identifier]VectorRecord
}

func openCollectionSpaceMeta(ctx context.Context, dir string, space collectionSpace) (*collectionSpaceMeta, error) {
	g := space.active()
	m := &collectionSpaceMeta{}
	for _, ref := range g.Parts {
		if err := collectionContextError(ctx); err != nil {
			return nil, errors.Join(err, m.Close())
		}
		part, err := openCollectionPartMeta(collectionPartMetaPath(dir, ref.ID), ref.Count, ref.MetaSize)
		if err != nil {
			return nil, errors.Join(err, m.Close())
		}
		m.parts = append(m.parts, part)
	}
	var err error
	m.delta, err = readCollectionDelta(ctx, dir, space.Spec.Dims, g)
	if err != nil {
		return nil, errors.Join(err, m.Close())
	}
	return m, nil
}

func (m *collectionSpaceMeta) Close() error {
	var err error
	for _, part := range m.parts {
		err = errors.Join(err, part.Close())
	}
	m.parts, m.delta = nil, nil
	return err
}

func (m *collectionSpaceMeta) matches(id string, revision []byte) bool {
	if rec, ok := m.delta[Identifier(id)]; ok {
		return rec.Revision == string(revision)
	}
	for pos := len(m.parts) - 1; pos >= 0; pos-- {
		if _, rev, ok := m.parts[pos].Lookup([]byte(id)); ok {
			return bytes.Equal(rev, revision)
		}
	}
	return false
}

type collectionReconciliation struct {
	status    VectorSpaceStatus
	stale     []*roaring.Bitmap
	deltaLive map[Identifier][]float32
}

func reconcileCollectionSpace(ctx context.Context, text *Reader, space collectionSpace,
	m *collectionSpaceMeta, updates []VectorRecord) (collectionReconciliation, error) {
	state := collectionReconciliation{stale: make([]*roaring.Bitmap, len(m.parts))}
	docs, err := text.Count()
	if err != nil {
		return state, err
	}
	state.status = VectorSpaceStatus{Spec: space.Spec, Generation: space.active().ID, Documents: int(docs)}
	if epoch := space.active().SyncedTextEpoch; epoch != 0 && epoch == text.reader.Epoch() {
		m.applyUpdates(updates)
		state.reconcileSynced(m)
	} else if len(m.parts) == 0 && len(m.delta) <= collectionDeltaPointLimit {
		for _, record := range updates {
			delete(m.delta, record.ID)
		}
		if err := state.reconcileDelta(ctx, text, m.delta); err != nil {
			return state, err
		}
		m.applyUpdates(updates)
		for _, record := range updates {
			state.addLiveDelta(record)
		}
		state.status.StaleVectors = len(m.delta) - len(state.deltaLive)
	} else {
		m.applyUpdates(updates)
		if err := state.reconcileText(ctx, text, m); err != nil {
			return state, err
		}
	}
	state.status.ValidVectors += len(state.deltaLive)
	state.status.PendingVectors = state.status.Documents - state.status.ValidVectors
	return state, collectionContextError(ctx)
}

func (m *collectionSpaceMeta) applyUpdates(updates []VectorRecord) {
	if m.delta == nil && len(updates) != 0 {
		m.delta = make(map[Identifier]VectorRecord, len(updates))
	}
	for _, record := range updates {
		m.delta[record.ID] = record
	}
}

func (state *collectionReconciliation) reconcileSynced(m *collectionSpaceMeta) {
	for _, record := range m.delta {
		state.addLiveDelta(record)
		for pos := len(m.parts) - 1; pos >= 0; pos-- {
			if key, _, found := m.parts[pos].Lookup([]byte(record.ID)); found {
				state.markStale(pos, key)
				break
			}
		}
	}
	for pos, part := range m.parts {
		state.status.ValidVectors += part.Count()
		if stale := state.stale[pos]; stale != nil {
			state.status.ValidVectors -= int(stale.GetCardinality())
		}
	}
}

func (s *collectionReconciliation) reconcileDelta(ctx context.Context, text *Reader, delta map[Identifier]VectorRecord) error {
	var buf [collectionRevisionBatchSize]string
	ids := buf[:0]
	for id := range delta {
		ids = append(ids, string(id))
		if len(ids) == len(buf) {
			if err := s.reconcileDeltaBatch(ctx, text, delta, ids); err != nil {
				return err
			}
			ids = buf[:0]
		}
	}
	return s.reconcileDeltaBatch(ctx, text, delta, ids)
}

func (s *collectionReconciliation) reconcileDeltaBatch(ctx context.Context, text *Reader,
	delta map[Identifier]VectorRecord, ids []string) error {
	return visitCollectionRevisions(ctx, text, ids, func(pos int, rev []byte) bool {
		record := delta[Identifier(ids[pos])]
		if string(rev) == record.Revision {
			s.addLiveDelta(record)
		}
		return true
	})
}

func (s *collectionReconciliation) addLiveDelta(record VectorRecord) {
	if s.deltaLive == nil {
		s.deltaLive = make(map[Identifier][]float32)
	}
	s.deltaLive[record.ID] = record.Vector
}

func (s *collectionReconciliation) markStale(part int, key uint64) {
	if s.stale[part] == nil {
		s.stale[part] = roaring.New()
	}
	s.stale[part].Add(uint32(key))
}

func (m *collectionSpaceMeta) covered(part int, id []byte) bool {
	if _, ok := m.delta[Identifier(collectionMappedString(id))]; ok {
		return true
	}
	for pos := part + 1; pos < len(m.parts); pos++ {
		if _, _, ok := m.parts[pos].Lookup(id); ok {
			return true
		}
	}
	return false
}

type collectionPartLive struct {
	bits  []uint64
	count int
}

func (s *collectionReconciliation) reconcileText(ctx context.Context, text *Reader, m *collectionSpaceMeta) error {
	live := make([]collectionPartLive, len(m.parts))
	for pos, part := range m.parts {
		live[pos].bits = make([]uint64, (part.Count()-1)/64+1)
	}
	if err := s.scanCollectionRevisions(ctx, text, m, live); err != nil {
		return err
	}
	s.status.StaleVectors = len(m.delta) - len(s.deltaLive)
	for pos, part := range m.parts {
		if err := collectionContextError(ctx); err != nil {
			return err
		}
		s.status.ValidVectors += live[pos].count
		if live[pos].count < part.Count() {
			if err := s.reconcileStalePart(ctx, m, pos, live[pos].bits); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *collectionReconciliation) scanCollectionRevisions(ctx context.Context, text *Reader, m *collectionSpaceMeta,
	live []collectionPartLive) (retErr error) {
	iter, err := text.reader.PostingsIterator(nil, "", false, false, false)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, iter.Close()) }()
	var idScratch, revScratch [64]byte
	id, revision := idScratch[:0], revScratch[:0]
	visit := func(name string, value []byte) bool {
		switch name {
		case _idField:
			id = append(id[:0], value...)
		case collectionRevisionField:
			revision = append(revision[:0], value...)
		}
		return len(id) == 0 || len(revision) == 0
	}
	for {
		if err := collectionContextError(ctx); err != nil {
			return err
		}
		posting, err := iter.Next()
		if err != nil || posting == nil {
			return err
		}
		id, revision = id[:0], revision[:0]
		if err := text.VisitStoredFields(posting.Number(), visit); err != nil {
			return err
		}
		if len(id) == 0 || len(revision) == 0 {
			return fmt.Errorf("%w: missing document ID or revision", ErrCollectionCorrupt)
		}
		s.markLiveRevision(m, live, id, revision)
	}
}

func (s *collectionReconciliation) markLiveRevision(m *collectionSpaceMeta, live []collectionPartLive, id, revision []byte) {
	if record, ok := m.delta[Identifier(collectionMappedString(id))]; ok {
		if record.Revision == collectionMappedString(revision) {
			s.addLiveDelta(record)
		}
		return
	}
	for pos := len(m.parts) - 1; pos >= 0; pos-- {
		if key, rev, ok := m.parts[pos].Lookup(id); ok {
			if bytes.Equal(rev, revision) {
				slot := key - 1
				mask := uint64(1) << (slot % 64)
				if word := &live[pos].bits[slot/64]; *word&mask == 0 {
					*word |= mask
					live[pos].count++
				}
			}
			return
		}
	}
}

func (s *collectionReconciliation) reconcileStalePart(ctx context.Context, m *collectionSpaceMeta, pos int, live []uint64) error {
	part := m.parts[pos]
	stale := roaring.New()
	for word, set := range live {
		missing := ^set
		if remaining := part.Count() - word*64; remaining < 64 {
			missing &= (uint64(1) << remaining) - 1
		}
		for ; missing != 0; missing &= missing - 1 {
			stale.Add(uint32(word*64 + bits.TrailingZeros64(missing) + 1))
		}
	}
	s.stale[pos] = stale
	iter := stale.Iterator()
	for iter.HasNext() {
		if err := collectionContextError(ctx); err != nil {
			return err
		}
		key := uint64(iter.Next())
		id, idOK := part.IDBytes(key)
		_, revOK := part.RevBytes(key)
		if !idOK || !revOK {
			return fmt.Errorf("%w: %s", ErrCollectionCorrupt, collectionPartMetadataError)
		}
		if !m.covered(pos, id) {
			s.status.StaleVectors++
		}
	}
	return nil
}

func collectionMappedString(data []byte) string {
	return unsafe.String(unsafe.SliceData(data), len(data)) // #nosec G103
}

func visitCollectionRevisions(ctx context.Context, text *Reader, ids []string, visit func(int, []byte) bool) error {
	if err := collectionContextError(ctx); err != nil || len(ids) == 0 {
		return err
	}
	numbers, err := text.reader.DocNumbersByIDs(ids)
	if err != nil {
		return err
	}
	for pos, id := range ids {
		if err := collectionContextError(ctx); err != nil {
			return err
		}
		keepGoing := true
		if number, live := numbers[id]; live {
			found := false
			if err := text.VisitStoredFields(number, func(name string, value []byte) bool {
				if name != collectionRevisionField || len(value) == 0 {
					return true
				}
				found = true
				keepGoing = visit(pos, value)
				return false
			}); err != nil {
				return err
			}
			if !found {
				return fmt.Errorf("%w: missing document revision", ErrCollectionCorrupt)
			}
		} else {
			keepGoing = visit(pos, nil)
		}
		if !keepGoing {
			break
		}
	}
	return collectionContextError(ctx)
}
