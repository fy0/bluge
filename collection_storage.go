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
	state, err := reconcileCollectionSpace(ctx, text, space, meta, records)
	if err != nil {
		return g, 0, err
	}
	if len(records) == 0 && !collectionNeedsCompaction(space, state) {
		return g, 0, nil
	}
	return c.stageCollectionGeneration(dir, space, meta, state, text.reader.Epoch())
}

func collectionNeedsCompaction(space collectionSpace, state collectionReconciliation) bool {
	g := space.active()
	if g.DeltaRecords != 0 {
		return true
	}
	limit := space.Spec.SegmentMaxVectors
	for pos, part := range g.Parts {
		if state.stale[pos] != nil || (limit > 0 && int(part.Count) > limit) {
			return true
		}
	}
	return false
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
	state collectionReconciliation, textEpoch uint64) (g collectionGenerationState, next uint64, retErr error) {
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
	if err := b.merge(meta, state); err != nil {
		return g, 0, err
	}
	slices.SortFunc(b.parts, func(left, right collectionPartRef) int { return cmp.Compare(left.ID, right.ID) })
	g = collectionGenerationState{ID: lastGen + 1, Parts: b.parts, SyncedTextEpoch: textEpoch}
	return g, b.next, nil
}

func (b *collectionPartBuilder) merge(meta *collectionSpaceMeta, state collectionReconciliation) error {
	limit := b.space.Spec.SegmentMaxVectors
	for pos, ref := range b.space.active().Parts {
		stale := state.stale[pos]
		if limit > 0 && int(ref.Count) == limit && stale == nil {
			b.parts = append(b.parts, ref)
			continue
		}
		if stale != nil && stale.GetCardinality() == uint64(ref.Count) {
			continue
		}
		if err := b.copyPart(ref, meta.parts[pos], stale); err != nil {
			return err
		}
	}
	for _, id := range sortedMapKeys(state.deltaLive) {
		if err := b.add(VectorRecord{ID: id, Revision: meta.delta[id].Revision, Vector: state.deltaLive[id]}); err != nil {
			return err
		}
	}
	return b.flush()
}

func (b *collectionPartBuilder) copyPart(ref collectionPartRef, meta *collectionPartMeta, stale *roaring.Bitmap) (retErr error) {
	part, err := openCollectionPartVectors(b.config, b.space, ref)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, part.Close()) }()
	for slot := range meta.Count() {
		key := uint64(slot) + 1
		if collectionKeyStale(stale, key) {
			continue
		}
		id, _ := meta.IDBytes(key)
		rev, _ := meta.RevBytes(key)
		vector := make([]float32, b.space.Spec.Dims)
		if err := part.readVector(key, vector); err != nil {
			return err
		}
		record := VectorRecord{ID: Identifier(collectionMappedString(id)), Revision: collectionMappedString(rev), Vector: vector}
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
	if err := fsatomic.Publish(vec, collectionPartVecPath(b.dir, ref.ID)); err != nil {
		return err
	}
	if err := fsatomic.Publish(meta, collectionPartMetaPath(b.dir, ref.ID)); err != nil {
		return err
	}
	b.parts = append(b.parts, ref)
	b.next++
	clear(b.records)
	b.records = b.records[:0]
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
