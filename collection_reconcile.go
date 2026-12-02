package bluge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"unsafe"

	"github.com/RoaringBitmap/roaring/v2"
)

const collectionRevisionBatchSize = 64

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
	for _, record := range updates {
		delete(m.delta, record.ID)
	}
	if err := state.reconcileDelta(ctx, text, m.delta); err != nil {
		return state, err
	}
	if m.delta == nil && len(updates) != 0 {
		m.delta = make(map[Identifier]VectorRecord, len(updates))
	}
	for _, record := range updates {
		m.delta[record.ID] = record
		state.addLiveDelta(record)
	}
	for pos := range m.parts {
		if err := state.reconcilePart(ctx, text, m, pos); err != nil {
			return state, err
		}
	}
	state.status.PendingVectors = state.status.Documents - state.status.ValidVectors
	return state, collectionContextError(ctx)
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
		if string(rev) != record.Revision {
			s.status.StaleVectors++
		} else {
			s.addLiveDelta(record)
		}
		return true
	})
}

func (s *collectionReconciliation) addLiveDelta(record VectorRecord) {
	s.status.ValidVectors++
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
	if _, ok := m.delta[Identifier(id)]; ok {
		return true
	}
	for pos := part + 1; pos < len(m.parts); pos++ {
		if _, _, ok := m.parts[pos].Lookup(id); ok {
			return true
		}
	}
	return false
}

func (s *collectionReconciliation) reconcilePart(ctx context.Context, text *Reader, m *collectionSpaceMeta, part int) error {
	meta := m.parts[part]
	var ids [collectionRevisionBatchSize]string
	var keys [collectionRevisionBatchSize]uint64
	var revisions [collectionRevisionBatchSize][]byte
	for start := 0; start < meta.Count(); start += collectionRevisionBatchSize {
		if err := collectionContextError(ctx); err != nil {
			return err
		}
		count := 0
		for slot := start; slot < min(start+collectionRevisionBatchSize, meta.Count()); slot++ {
			key := uint64(slot) + 1
			id, idOK := meta.IDBytes(key)
			rev, revOK := meta.RevBytes(key)
			if !idOK || !revOK {
				return fmt.Errorf("%w: invalid part metadata row", ErrCollectionCorrupt)
			}
			if m.covered(part, id) {
				s.markStale(part, key)
				continue
			}
			ids[count], keys[count], revisions[count] = collectionMappedString(id), key, rev
			count++
		}
		if err := visitCollectionRevisions(ctx, text, ids[:count], func(pos int, rev []byte) bool {
			if bytes.Equal(rev, revisions[pos]) {
				s.status.ValidVectors++
			} else {
				s.status.StaleVectors++
				s.markStale(part, keys[pos])
			}
			return true
		}); err != nil {
			return err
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
