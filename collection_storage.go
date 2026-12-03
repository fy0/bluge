// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package bluge

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/RoaringBitmap/roaring/v2"

	"github.com/fy0/bluge/internal/fsatomic"
)

var errCollectionIDOverflow = errors.New("collection generation or part ID overflow")

const (
	collectionPendingPrefix  = ".pending-"
	collectionPendingPattern = collectionPendingPrefix + "*"
)

type collectionManifest struct {
	Version  int    `json:"version"`
	CorpusID string `json:"corpus_id"`
	Storage  string `json:"storage"`
}

type collectionSpace struct {
	Version      int                         `json:"version"`
	CorpusID     string                      `json:"corpus_id"`
	Spec         VectorSpaceSpec             `json:"spec"`
	Storage      string                      `json:"storage"`
	Quantization VectorQuantization          `json:"quantization,omitempty"`
	NextPartID   uint64                      `json:"next_part_id"`
	Generations  []collectionGenerationState `json:"generations"`
}

type collectionGenerationState struct {
	ID              uint64              `json:"id"`
	Parts           []collectionPartRef `json:"parts"`
	DeltaLength     int64               `json:"delta_length,omitempty"`
	DeltaRecords    int                 `json:"delta_records,omitempty"`
	SyncedTextEpoch uint64              `json:"synced_text_epoch,omitempty"`
}

func (space collectionSpace) active() collectionGenerationState {
	if len(space.Generations) == 0 {
		return collectionGenerationState{}
	}
	return space.Generations[len(space.Generations)-1]
}

func loadCollectionManifest(config CollectionConfig, create bool) (collectionManifest, error) {
	path := filepath.Join(config.Path, "collection.json")
	var m collectionManifest
	err := readCollectionJSON(path, &m)
	if errors.Is(err, os.ErrNotExist) && create {
		// A lost manifest must not silently assign a new identity to old data.
		entries, readErr := os.ReadDir(config.Path)
		if readErr != nil {
			return m, readErr
		}
		for _, e := range entries {
			if e.Name() != "collection.lock" && e.Name() != "generations.lock" && !strings.HasPrefix(e.Name(), collectionPendingPrefix) {
				return m, fmt.Errorf("%w: collection manifest missing in nonempty directory", ErrCollectionCorrupt)
			}
		}
		m.CorpusID, err = newCollectionToken()
		if err != nil {
			return m, err
		}
		m.Version, m.Storage = collectionFormatVersion, config.VectorStorage
		err = writeCollectionJSON(path, m)
	}
	if err != nil {
		return m, err
	}
	if m.Version != collectionFormatVersion || m.CorpusID == "" || m.Storage != config.VectorStorage {
		return m, fmt.Errorf("%w: collection version, identity or storage mismatch", ErrCollectionCorrupt)
	}
	return m, nil
}

func collectionSpacePath(root, id string) string {
	// Prefixing also avoids Windows reserved device names such as "con".
	return filepath.Join(root, "vectors", "space-"+id)
}

func selectCollectionSpaces(spaces map[string]collectionSpace, spaceIDs []string) (map[string]collectionSpace, error) {
	if len(spaceIDs) == 0 {
		return spaces, nil
	}
	selected := make(map[string]collectionSpace, len(spaceIDs))
	for _, id := range spaceIDs {
		space, ok := spaces[id]
		if !ok {
			return nil, fmt.Errorf("%w: %q", ErrVectorSpaceNotFound, id)
		}
		selected[id] = space
	}
	return selected, nil
}

func loadCollectionSpaces(root, corpus string, spaceIDs ...string) (map[string]collectionSpace, error) {
	spaces := make(map[string]collectionSpace)
	entries, err := os.ReadDir(filepath.Join(root, "vectors"))
	if errors.Is(err, os.ErrNotExist) {
		return selectCollectionSpaces(spaces, spaceIDs)
	}
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "space-") {
			continue
		}
		if len(spaceIDs) != 0 && !slices.Contains(spaceIDs, strings.TrimPrefix(e.Name(), "space-")) {
			continue
		}
		dir := filepath.Join(root, "vectors", e.Name())
		var space collectionSpace
		if err := readCollectionJSON(filepath.Join(dir, "spec.json"), &space); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				if err = checkCollectionMissingSpec(dir); err == nil {
					continue
				}
			}
			return nil, err
		}
		if space.Version != collectionFormatVersion || space.CorpusID != corpus ||
			"space-"+space.Spec.ID != e.Name() {
			return nil, fmt.Errorf("%w: invalid vector space %q", ErrCollectionCorrupt, e.Name())
		}
		if err := validateCollectionCatalog(space); err != nil {
			return nil, err
		}
		spaces[space.Spec.ID] = space
	}
	return selectCollectionSpaces(spaces, spaceIDs)
}

func checkCollectionMissingSpec(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, collectionPartPrefix) || strings.HasPrefix(name, collectionDeltaPrefix) ||
			strings.HasPrefix(name, collectionLeasePrefix) {
			return fmt.Errorf("%w: missing vector space specification", ErrCollectionCorrupt)
		}
	}
	return nil
}

func collectionDiskIDs(dir string) (generation, part uint64, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, 0, err
	}
	for _, e := range entries {
		kind, id, err := collectionFileID(e.Name())
		if err != nil {
			return 0, 0, err
		}
		switch kind {
		case collectionPartPrefix:
			part = max(part, id)
		case collectionDeltaPrefix, collectionLeasePrefix:
			generation = max(generation, id)
		}
	}
	return generation, part, nil
}

func readCollectionJSON(path string, value interface{}) error {
	// #nosec G703 -- Paths come from the trusted collection configuration or local benchmark files.
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, value); err != nil {
		return fmt.Errorf("%w: %s: %v", ErrCollectionCorrupt, path, err)
	}
	return nil
}

func writeCollectionJSON(path string, value interface{}) error {
	return writeCollectionJSONFile(path, value, false)
}

func replaceCollectionJSON(path string, value interface{}) error {
	return writeCollectionJSONFile(path, value, true)
}

func writeCollectionJSONFile(path string, value interface{}, replace bool) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), collectionPendingPattern) // #nosec G703
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(data)
	err = errors.Join(writeErr, f.Sync(), f.Close())
	if err != nil {
		return err
	}
	if replace {
		return fsatomic.Replace(f.Name(), path)
	}
	return fsatomic.Publish(f.Name(), path)
}

func syncCollectionFile(path string) (int64, error) {
	// #nosec G703 -- Collection file paths come from the configured directory.
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return 0, err
	}
	info, statErr := f.Stat()
	if err := errors.Join(statErr, f.Sync(), f.Close()); err != nil {
		return 0, err
	}
	return info.Size(), nil
}

func (c *Collection) UpsertVectors(spaceID string, records []VectorRecord) (retErr error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.check(); err != nil {
		return err
	}
	space, ok := c.spaces[spaceID]
	if !ok {
		return ErrVectorSpaceNotFound
	}
	if len(records) == 0 {
		return nil
	}
	ids, err := validateCollectionVectorRecords(space.Spec, records)
	if err != nil {
		return err
	}
	text, err := c.writer.Reader()
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, text.Close()) }()
	if err := checkCollectionVectorRevisions(text, ids, records); err != nil {
		return err
	}
	size := collectionDeltaPayloadSize(records)
	if c.deltaFits(space.active(), records, size) {
		return c.appendDelta(space, records, size, text.reader.Epoch())
	}
	return c.consolidateSpace(text, space, records)
}

func validateCollectionVectorRecords(spec VectorSpaceSpec, records []VectorRecord) ([]string, error) {
	ids := make([]string, len(records))
	seen := make(map[Identifier]struct{}, len(records))
	for pos, record := range records {
		_, duplicate := seen[record.ID]
		if record.ID == "" || record.Revision == "" || duplicate {
			return nil, errors.New("invalid vector identity")
		}
		seen[record.ID] = struct{}{}
		ids[pos] = string(record.ID)
		if len(record.Vector) != spec.Dims {
			return nil, ErrVectorInvalidDimension
		}
		if err := validateVectorValues(record.Vector); err != nil {
			return nil, err
		}
	}
	return ids, nil
}

func checkCollectionVectorRevisions(text *Reader, ids []string, records []VectorRecord) error {
	var conflicts []Identifier
	err := visitCollectionRevisions(context.Background(), text, ids, func(pos int, revision []byte) bool {
		if records[pos].Revision != string(revision) {
			conflicts = append(conflicts, records[pos].ID)
		}
		return true
	})
	if err != nil {
		return err
	}
	if len(conflicts) != 0 {
		return &VectorRevisionConflictError{IDs: conflicts}
	}
	return nil
}

// CompactVectors merges the committed delta and removes stale vectors in the selected spaces.
func (c *Collection) CompactVectors(spaceIDs ...string) (retErr error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.check(); err != nil {
		return err
	}
	spaces, err := selectCollectionSpaces(c.spaces, spaceIDs)
	if err != nil {
		return err
	}
	text, err := c.writer.Reader()
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, text.Close()) }()
	for _, spec := range sortedCollectionSpecs(spaces) {
		space := spaces[spec.ID]
		if space.active().ID != 0 {
			if err := c.consolidateSpace(text, space, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *Collection) consolidateSpace(text *Reader, space collectionSpace, records []VectorRecord) error {
	g, nextPart, err := c.buildCollectionGeneration(text, space, records)
	if err != nil || g.ID == 0 {
		return err
	}
	if err := c.writer.chill.SyncSnapshot(g.SyncedTextEpoch); err != nil {
		return err
	}
	if err := c.commitCollectionSpace(space.Spec.ID, func(current *collectionSpace) {
		current.Generations = append(current.Generations, g)
		current.NextPartID = nextPart
	}); err != nil {
		return err
	}
	_, c.maintenanceErr = maintainCollection(context.Background(), c.config, c.corpus, space.Spec.ID)
	return nil
}

func (c *Collection) buildCollectionGeneration(text *Reader, space collectionSpace,
	records []VectorRecord) (g collectionGenerationState, next uint64, retErr error) {
	ctx := context.Background()
	dir := collectionSpacePath(c.config.Path, space.Spec.ID)
	meta, err := openCollectionSpaceMeta(ctx, dir, space)
	if err != nil {
		return g, 0, err
	}
	defer func() { retErr = errors.Join(retErr, meta.Close()) }()
	epoch := text.reader.Epoch()
	if len(records) != 0 && space.Spec.SegmentMaxVectors > 0 {
		var state collectionReconciliation
		for _, record := range records {
			delete(meta.delta, record.ID)
		}
		if err := state.reconcileDelta(ctx, text, meta.delta); err != nil {
			return g, 0, err
		}
		incoming := collectionLiveDeltaRecords(meta, state)
		incoming = append(incoming, records...)
		return c.stageCollectionGeneration(dir, space, meta, state, incoming, epoch)
	}
	state, err := reconcileCollectionSpace(ctx, text, space, meta, records)
	if err != nil {
		return g, 0, err
	}
	if len(records) == 0 && !collectionNeedsCompaction(space, state) {
		return g, 0, nil
	}
	return c.stageCollectionGeneration(dir, space, meta, state, nil, epoch)
}

func collectionNeedsCompaction(space collectionSpace, state collectionReconciliation) bool {
	g := space.active()
	if g.DeltaRecords != 0 {
		return true
	}
	limit := space.Spec.SegmentMaxVectors
	small, half := 0, max(1, limit/2)
	for pos, part := range g.Parts {
		if state.stale[pos] != nil {
			return true
		}
		count := int(part.Count)
		if limit > 0 {
			if count > limit || part.Format != collectionPartFormat(space, count) {
				return true
			}
			if count < half {
				small++
			}
		}
	}
	return small >= 2
}

type collectionPartBuilder struct {
	config       CollectionConfig
	space        collectionSpace
	dir, staging string
	next         uint64
	parts        []collectionPartRef
	records      []VectorRecord
}

func (c *Collection) stageCollectionGeneration(dir string, space collectionSpace, meta *collectionSpaceMeta,
	state collectionReconciliation, incoming []VectorRecord, textEpoch uint64) (g collectionGenerationState, next uint64, retErr error) {
	lastGen, lastPart, err := collectionDiskIDs(dir)
	if err != nil {
		return g, 0, err
	}
	lastGen = max(lastGen, space.active().ID)
	if lastGen == math.MaxUint64 || lastPart == math.MaxUint64 {
		return g, 0, errCollectionIDOverflow
	}
	staging, err := os.MkdirTemp(dir, collectionPendingPattern) // #nosec G703
	if err != nil {
		return g, 0, err
	}
	defer func() { retErr = errors.Join(retErr, os.RemoveAll(staging)) }() // #nosec G703
	b := collectionPartBuilder{config: c.config, space: space, dir: dir, staging: staging,
		next: max(space.NextPartID, lastPart+1), parts: []collectionPartRef{}}
	var shadowed []VectorRecord
	if len(incoming) != 0 {
		textEpoch, shadowed, err = b.mergeStream(meta, state, incoming, textEpoch)
	} else {
		err = b.compact(meta, state)
	}
	if err != nil {
		return g, 0, err
	}
	slices.SortFunc(b.parts, func(left, right collectionPartRef) int { return cmp.Compare(left.ID, right.ID) })
	g = collectionGenerationState{ID: lastGen + 1, Parts: b.parts, SyncedTextEpoch: textEpoch}
	if err := writeCollectionDeltaShadows(dir, &g, shadowed); err != nil {
		return g, 0, err
	}
	return g, b.next, nil
}

func (b *collectionPartBuilder) mergeStream(meta *collectionSpaceMeta, state collectionReconciliation,
	incoming []VectorRecord, textEpoch uint64) (uint64, []VectorRecord, error) {
	active := b.space.active()
	kept := len(active.Parts)
	tailLive := 0
	if kept > 0 && int(active.Parts[kept-1].Count) < b.space.Spec.SegmentMaxVectors {
		tail, tailMeta := active.Parts[kept-1], meta.parts[kept-1]
		stale := collectionStreamTailStale(tailMeta, meta, state, incoming)
		live := collectionPartLiveCount(tail, stale)
		if live+len(incoming) <= b.space.Spec.SegmentMaxVectors {
			kept--
			tailLive = live
			b.parts = append(b.parts, active.Parts[:kept]...)
			if err := b.rewritePart(tail, tailMeta, stale, incoming); err != nil {
				return 0, nil, err
			}
		}
	}
	if kept == len(active.Parts) {
		b.parts = append(b.parts, active.Parts...)
		if err := b.packRecords(incoming); err != nil {
			return 0, nil, err
		}
	}
	keptMeta := meta.parts[:kept]
	shadowed := collectionDeltaShadows(keptMeta, meta, state)
	if len(shadowed) != 0 || (active.SyncedTextEpoch != textEpoch && (kept != 0 || tailLive != 0)) {
		return 0, shadowed, nil
	}
	for _, record := range incoming {
		if collectionPartsContain(keptMeta, record.ID) {
			return 0, nil, nil
		}
	}
	return textEpoch, nil, nil
}

func collectionStreamTailStale(tail *collectionPartMeta, meta *collectionSpaceMeta, state collectionReconciliation,
	incoming []VectorRecord) *roaring.Bitmap {
	var stale *roaring.Bitmap
	mark := func(id Identifier) {
		if key, _, found := tail.Lookup([]byte(id)); found {
			if stale == nil {
				stale = roaring.New()
			}
			stale.Add(uint32(key))
		}
	}
	for _, record := range incoming {
		mark(record.ID)
	}
	for id := range meta.delta {
		if _, live := state.deltaLive[id]; !live {
			mark(id)
		}
	}
	return stale
}

func collectionPartsContain(parts []*collectionPartMeta, id Identifier) bool {
	key := []byte(id)
	for _, part := range parts {
		if _, _, found := part.Lookup(key); found {
			return true
		}
	}
	return false
}

func collectionDeltaShadows(kept []*collectionPartMeta, meta *collectionSpaceMeta, state collectionReconciliation) []VectorRecord {
	var shadowed []VectorRecord
	for id, record := range meta.delta {
		if _, live := state.deltaLive[id]; !live && collectionPartsContain(kept, id) {
			shadowed = append(shadowed, record)
		}
	}
	return shadowed
}

func writeCollectionDeltaShadows(dir string, g *collectionGenerationState, records []VectorRecord) error {
	for len(records) != 0 {
		size, count := int64(4), 0
		for count < len(records) {
			rowSize := collectionDeltaPayloadSize(records[count:count+1]) - 4
			if size+rowSize > maxVectorBlobSize {
				break
			}
			size += rowSize
			count++
		}
		length, err := appendCollectionDelta(dir, *g, encodeCollectionDelta(records[:count], size))
		if err != nil {
			return err
		}
		g.DeltaLength = length
		g.DeltaRecords += count
		records = records[count:]
	}
	return nil
}

func (b *collectionPartBuilder) compact(meta *collectionSpaceMeta, state collectionReconciliation) error {
	limit := b.space.Spec.SegmentMaxVectors
	refs := b.space.active().Parts
	delta := collectionLiveDeltaRecords(meta, state)
	if limit == 0 && len(refs) == 1 {
		return b.rewritePart(refs[0], meta.parts[0], state.stale[0], delta)
	}
	var fragments []int
	for pos, ref := range refs {
		stale := state.stale[pos]
		live := collectionPartLiveCount(ref, stale)
		if live == 0 {
			continue
		}
		if live < max(1, limit/2) || live > limit {
			fragments = append(fragments, pos)
			continue
		}
		if err := b.rewritePart(ref, meta.parts[pos], stale, nil); err != nil {
			return err
		}
	}
	for _, pos := range fragments {
		if err := b.copyPart(refs[pos], meta.parts[pos], state.stale[pos]); err != nil {
			return err
		}
	}
	return b.packRecords(delta)
}

func collectionLiveDeltaRecords(meta *collectionSpaceMeta, state collectionReconciliation) []VectorRecord {
	records := make([]VectorRecord, 0, len(state.deltaLive))
	for _, id := range sortedMapKeys(state.deltaLive) {
		records = append(records, meta.delta[id])
	}
	return records
}

func collectionPartLiveCount(ref collectionPartRef, stale *roaring.Bitmap) int {
	if stale == nil {
		return int(ref.Count)
	}
	return int(ref.Count) - int(stale.GetCardinality())
}

func (b *collectionPartBuilder) rewritePart(ref collectionPartRef, meta *collectionPartMeta,
	stale *roaring.Bitmap, additions []VectorRecord) error {
	if stale == nil && len(additions) == 0 && ref.Format == collectionPartFormat(b.space, int(ref.Count)) {
		b.parts = append(b.parts, ref)
		return nil
	}
	if updated, err := b.updateCollectionNativePart(ref, meta, stale, additions); err != nil || updated {
		return err
	}
	if collectionPartLiveCount(ref, stale) != 0 {
		if err := b.copyPart(ref, meta, stale); err != nil {
			return err
		}
	}
	return b.packRecords(additions)
}

func (b *collectionPartBuilder) packRecords(records []VectorRecord) error {
	for _, record := range records {
		if err := b.add(record); err != nil {
			return err
		}
	}
	return b.flush()
}

func (b *collectionPartBuilder) copyPart(ref collectionPartRef, meta *collectionPartMeta, stale *roaring.Bitmap) (retErr error) {
	part, err := openCollectionPartVectors(b.config, b.space, ref, true)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, part.Close()) }()
	for slot := range meta.Count() {
		key := uint64(slot) + 1
		if collectionKeyStale(stale, key) {
			continue
		}
		entry, err := collectionMetaEntryAt(meta, key)
		if err != nil {
			return err
		}
		vector := make([]float32, b.space.Spec.Dims)
		if err := part.readVector(key, vector); err != nil {
			return err
		}
		record := VectorRecord{ID: entry.ID, Revision: entry.Revision, Vector: vector}
		if err := b.add(record); err != nil {
			return err
		}
	}
	return nil
}

func (b *collectionPartBuilder) add(record VectorRecord) error {
	b.records = append(b.records, record)
	if len(b.records) == b.space.Spec.SegmentMaxVectors {
		return b.flush()
	}
	return nil
}

func (b *collectionPartBuilder) flush() error {
	if len(b.records) == 0 {
		return nil
	}
	if b.next == math.MaxUint64 {
		return errCollectionIDOverflow
	}
	ref, vec, meta, err := buildCollectionPart(b.config, b.space, b.staging, b.next, b.records)
	if err != nil {
		return err
	}
	if err := b.publishPart(ref, vec, meta); err != nil {
		return err
	}
	clear(b.records)
	b.records = b.records[:0]
	return nil
}

func (b *collectionPartBuilder) publishPart(ref collectionPartRef, vec, meta string) error {
	if err := fsatomic.Publish(vec, collectionPartVecPath(b.dir, ref.ID)); err != nil {
		return err
	}
	if err := fsatomic.Publish(meta, collectionPartMetaPath(b.dir, ref.ID)); err != nil {
		return err
	}
	if ref.RescoreSize > 0 {
		if err := fsatomic.Publish(collectionPartRescorePath(b.staging, ref.ID), collectionPartRescorePath(b.dir, ref.ID)); err != nil {
			return err
		}
	}
	b.parts = append(b.parts, ref)
	b.next++
	return nil
}

func (c *Collection) commitCollectionSpace(id string, update func(*collectionSpace)) (retErr error) {
	gate, err := lockCollectionCoordinator(context.Background(), c.config.Path)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, gate.Close()) }()
	spaces, err := loadCollectionSpaces(c.config.Path, c.corpus, id)
	if err != nil {
		return err
	}
	current := spaces[id]
	update(&current)
	dir := collectionSpacePath(c.config.Path, id)
	if err := writeCollectionSpace(dir, &current); err != nil {
		c.writeErr = err
		return err
	}
	c.spaces[id] = current
	return nil
}
