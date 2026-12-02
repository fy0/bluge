// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package bluge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unsafe"

	"github.com/blevesearch/mmap-go"

	"github.com/fy0/bluge/internal/fsatomic"
)

type collectionManifest struct {
	Version  int    `json:"version"`
	CorpusID string `json:"corpus_id"`
	Storage  string `json:"storage"`
}

type collectionSpace struct {
	Version      int                `json:"version"`
	CorpusID     string             `json:"corpus_id"`
	Spec         VectorSpaceSpec    `json:"spec"`
	Storage      string             `json:"storage"`
	Quantization VectorQuantization `json:"quantization,omitempty"`
	Generation   uint64             `json:"-"`
	Generations  []uint64           `json:"generations"`
	DeltaLength  int64              `json:"delta_length,omitempty"`
	DeltaRecords int                `json:"delta_records,omitempty"`
}

type collectionVectorMetadata struct {
	Version    int                   `json:"version"`
	CorpusID   string                `json:"corpus_id"`
	Spec       VectorSpaceSpec       `json:"spec"`
	Generation uint64                `json:"generation"`
	Storage    string                `json:"storage"`
	IndexSize  int64                 `json:"index_size"`
	Revisions  map[Identifier]string `json:"revisions"`
	Native     *usearchManifest      `json:"native,omitempty"`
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
			if e.Name() != "collection.lock" && e.Name() != "generations.lock" && !strings.HasPrefix(e.Name(), ".pending-") {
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
		if len(space.Generations) != 0 {
			space.Generation = space.Generations[len(space.Generations)-1]
		}
		if err := validateCollectionCatalog(dir, space); err != nil {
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
		if strings.HasPrefix(name, "index-") || strings.HasPrefix(name, "metadata-") || strings.HasPrefix(name, collectionDeltaPrefix) {
			return fmt.Errorf("%w: missing vector space specification", ErrCollectionCorrupt)
		}
	}
	return nil
}

func collectionGeneration(dir string) (uint64, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	var max uint64
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, "lease-") {
			continue
		}
		n, recognized, err := collectionFileGeneration(name)
		if err != nil {
			return 0, err
		}
		if !recognized {
			continue
		}
		if n > max {
			max = n
		}
	}
	return max, nil
}

func collectionGenerationFiles(dir string, generation uint64) (string, string) {
	return filepath.Join(dir, fmt.Sprintf("index-%020d", generation)),
		filepath.Join(dir, fmt.Sprintf("metadata-%020d.json", generation))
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
	f, err := os.CreateTemp(filepath.Dir(path), ".pending-*")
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

func syncCollectionFile(path string) error {
	// #nosec G703 -- Collection file paths come from the configured directory.
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func loadCollectionVectorMetadata(config CollectionConfig, space collectionSpace) (*collectionVectorMetadata, error) {
	if space.Generation == 0 {
		return &collectionVectorMetadata{Version: collectionFormatVersion, CorpusID: space.CorpusID,
			Spec: space.Spec, Storage: space.Storage, Revisions: make(map[Identifier]string)}, nil
	}
	dir := collectionSpacePath(config.Path, space.Spec.ID)
	indexPath, metadataPath := collectionGenerationFiles(dir, space.Generation)
	var m collectionVectorMetadata
	if err := readCollectionJSON(metadataPath, &m); err != nil {
		return nil, err
	}
	if m.Version != collectionFormatVersion || m.CorpusID != space.CorpusID || m.Spec != space.Spec ||
		m.Generation != space.Generation || m.Storage != space.Storage || m.Revisions == nil {
		return nil, fmt.Errorf("%w: vector metadata mismatch", ErrCollectionCorrupt)
	}
	info, err := os.Stat(indexPath)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCollectionCorrupt, err)
	}
	if info.Size() != m.IndexSize || (m.IndexSize == 0 && len(m.Revisions) != 0) {
		return nil, fmt.Errorf("%w: index size mismatch", ErrCollectionCorrupt)
	}
	for id, revision := range m.Revisions {
		if id == "" || revision == "" {
			return nil, fmt.Errorf("%w: empty vector identity", ErrCollectionCorrupt)
		}
	}
	if m.Storage == vectorBackendUSearchName {
		if err := validateCollectionNativeMetadata(&m); err != nil {
			return nil, err
		}
	}
	return &m, nil
}

func validateCollectionNativeMetadata(m *collectionVectorMetadata) error {
	if len(m.Revisions) == 0 && m.IndexSize == 0 {
		return nil
	}
	field := VectorFieldSpec{Name: m.Spec.Field, Dims: m.Spec.Dims, Similarity: m.Spec.Similarity}
	if m.Native == nil || m.Native.Version != usearchManifestVersion || m.Native.NextKey == 0 ||
		len(m.Native.Fields) != 1 || m.Native.Fields[m.Spec.Field] != field {
		return fmt.Errorf("%w: invalid native manifest", ErrCollectionCorrupt)
	}
	keys := make(map[uint64]bool, len(m.Native.IDs))
	for id, key := range m.Native.IDs {
		if id == "" || key == 0 || keys[key] || key >= m.Native.NextKey {
			return fmt.Errorf("%w: invalid native key mapping", ErrCollectionCorrupt)
		}
		keys[key] = true
	}
	for id := range m.Revisions {
		if m.Native.IDs[string(id)] == 0 {
			return fmt.Errorf("%w: missing native key", ErrCollectionCorrupt)
		}
	}
	return nil
}

// openCollectionVectors opens a read-only generation or a private writable staging copy.
func openCollectionVectors(config CollectionConfig, space collectionSpace,
	m *collectionVectorMetadata, staging string) (VectorIndex, error) {
	indexPath, _ := collectionGenerationFiles(collectionSpacePath(config.Path, space.Spec.ID), space.Generation)
	if space.Storage == vectorBackendFlatName {
		f := newFlatVectorIndex("")
		if m.IndexSize != 0 || len(m.Revisions) != 0 {
			var err error
			f, err = loadFlatVectorIndex(indexPath)
			if err != nil {
				return nil, err
			}
			if len(f.vectors[space.Spec.Field]) != len(m.Revisions) {
				return nil, fmt.Errorf("%w: vector count mismatch", ErrCollectionCorrupt)
			}
		}
		f.path = ""
		if staging != "" {
			f.path = filepath.Join(staging, "index.flat")
		}
		return f, nil
	}
	return openCollectionUSearch(config, space, m, indexPath, staging)
}

func openCollectionUSearch(config CollectionConfig, space collectionSpace, m *collectionVectorMetadata,
	indexPath, staging string) (VectorIndex, error) {
	api, err := loadUSearchAPI(config.LibraryPath)
	if err != nil {
		return nil, err
	}
	native := newUsearchManifest()
	if m.Native != nil {
		native = *m.Native
	}
	options := config.USearchOptions
	options.Quantization = space.Quantization
	u := &usearchVectorIndex{api: api, root: staging, options: options, manifest: native,
		readOnly: staging == "",
		reverse:  make(map[uint64]Identifier, len(native.IDs)), indices: make(map[string]unsafe.Pointer)}
	for id, key := range native.IDs {
		u.reverse[key] = Identifier(id)
	}
	if m.IndexSize == 0 && len(m.Revisions) == 0 {
		return u, nil
	}
	var handle unsafe.Pointer
	if u.readOnly {
		view, err := mapCollectionUSearch(indexPath)
		if err != nil {
			return nil, err
		}
		u.mappedViews = append(u.mappedViews, view)
		handle = api.viewBuffer(view.mm)
	} else {
		handle = api.open(indexPath)
	}
	if handle == nil {
		return nil, errors.Join(fmt.Errorf("%w: cannot open native vector index", ErrCollectionCorrupt), u.Close())
	}
	u.indices[space.Spec.Field] = handle
	dims, count := api.dimensions(handle), api.size(handle)
	if dims != space.Spec.Dims || count != len(m.Revisions) {
		return nil, errors.Join(fmt.Errorf(
			"%w: native generation %d has dimensions=%d count=%d, expected dimensions=%d count=%d",
			ErrCollectionCorrupt, space.Generation, dims, count, space.Spec.Dims, len(m.Revisions)), u.Close())
	}
	return u, nil
}

func mapCollectionUSearch(path string) (usearchMappedView, error) {
	file, err := os.Open(path) // #nosec G703
	if err != nil {
		return usearchMappedView{}, fmt.Errorf("%w: open native vector index: %w", ErrCollectionCorrupt, err)
	}
	info, err := file.Stat()
	if err != nil {
		return usearchMappedView{}, errors.Join(fmt.Errorf("%w: stat native vector index: %w", ErrCollectionCorrupt, err), file.Close())
	}
	if info.Size() == 0 {
		return usearchMappedView{}, errors.Join(fmt.Errorf("%w: empty native vector index", ErrCollectionCorrupt), file.Close())
	}
	mm, err := mmap.Map(file, mmap.RDONLY, 0)
	if err != nil {
		return usearchMappedView{}, errors.Join(fmt.Errorf("%w: map native vector index: %w", ErrCollectionCorrupt, err), file.Close())
	}
	return usearchMappedView{mm: mm, file: file}, nil
}

func (c *Collection) UpsertVectors(spaceID string, records []VectorRecord) error {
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
	if err := c.loadRevisions(); err != nil {
		return err
	}
	seen, err := validateCollectionVectorRecords(space.Spec, records, c.revisions)
	if err != nil {
		return err
	}
	if space.Generation != 0 && len(records) <= c.config.DeltaMaxRecords-space.DeltaRecords {
		size := collectionDeltaPayloadSize(records)
		writeSize := size + collectionDeltaFrameHead
		if space.DeltaLength == 0 {
			writeSize += int64(len(collectionDeltaHeader))
		}
		if size <= maxVectorBlobSize && writeSize <= c.config.DeltaMaxBytes-space.DeltaLength {
			return c.appendDelta(space, records, size)
		}
	}
	return c.consolidateSpace(space, nil, records, seen)
}

// CompactVectors merges the committed delta and removes stale vectors in the selected spaces.
func (c *Collection) CompactVectors(spaceIDs ...string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.check(); err != nil {
		return err
	}
	spaces, err := selectCollectionSpaces(c.spaces, spaceIDs)
	if err != nil {
		return err
	}
	for _, spec := range sortedCollectionSpecs(spaces) {
		space := spaces[spec.ID]
		if space.Generation == 0 {
			continue
		}
		if err := c.compactSpace(space); err != nil {
			return err
		}
	}
	return nil
}

func (c *Collection) compactSpace(space collectionSpace) error {
	if err := c.loadRevisions(); err != nil {
		return err
	}
	m, err := loadCollectionVectorMetadata(c.config, space)
	if err != nil {
		return err
	}
	if space.DeltaRecords != 0 {
		return c.consolidateSpace(space, m, nil, nil)
	}
	for id, revision := range m.Revisions {
		if c.revisions[id] != revision {
			return c.consolidateSpace(space, m, nil, nil)
		}
	}
	return nil
}

func (c *Collection) consolidateSpace(space collectionSpace, m *collectionVectorMetadata,
	records []VectorRecord, seen map[Identifier]bool) (retErr error) {
	if m == nil {
		var err error
		m, err = loadCollectionVectorMetadata(c.config, space)
		if err != nil {
			return err
		}
	}
	dir := collectionSpacePath(c.config.Path, space.Spec.ID)
	delta, err := readCollectionDelta(dir, space)
	if err != nil {
		return err
	}
	last, err := collectionGeneration(dir)
	if err != nil {
		return err
	}
	staging, err := os.MkdirTemp(dir, ".pending-*")
	if err != nil {
		return err
	}
	defer func() {
		if err := os.RemoveAll(staging); err != nil {
			if retErr != nil {
				retErr = errors.Join(retErr, err)
			} else {
				c.maintenanceErr = errors.Join(c.maintenanceErr, err)
			}
		}
	}()
	source, err := c.stageVectors(space, m, staging, delta, records, seen)
	if err != nil {
		return err
	}
	m.Generation = last + 1
	return c.publishVectors(space, m, source)
}

func (c *Collection) vectorChanges(m *collectionVectorMetadata, records []VectorRecord,
	seen map[Identifier]bool, delta map[Identifier]VectorRecord) []VectorChange {
	changes := make([]VectorChange, 0, len(records)+len(delta))
	for id, revision := range m.Revisions {
		rec, covered := delta[id]
		if covered {
			revision = rec.Revision
		}
		if !seen[id] && c.revisions[id] != revision {
			changes = append(changes, VectorChange{ID: id, Delete: true})
			delete(m.Revisions, id)
		}
	}
	for _, id := range sortedMapKeys(delta) {
		rec := delta[id]
		if !seen[id] && c.revisions[id] == rec.Revision {
			changes = append(changes, collectionVectorChange(m, rec))
		}
	}
	for _, r := range records {
		changes = append(changes, collectionVectorChange(m, r))
	}
	return changes
}

func collectionVectorChange(m *collectionVectorMetadata, record VectorRecord) VectorChange {
	m.Revisions[record.ID] = record.Revision
	return VectorChange{ID: record.ID, Field: m.Spec.Field, Vector: record.Vector, Similarity: m.Spec.Similarity}
}

func (c *Collection) stageVectors(space collectionSpace, m *collectionVectorMetadata,
	staging string, delta map[Identifier]VectorRecord, records []VectorRecord, seen map[Identifier]bool) (source string, err error) {
	vectors, err := openCollectionVectors(c.config, space, m, staging)
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, vectors.Close()) }()
	changes := c.vectorChanges(m, records, seen, delta)
	if len(m.Revisions) == 0 {
		m.Native = nil
		file, err := os.CreateTemp(staging, "empty-*")
		if err != nil {
			return "", err
		}
		return file.Name(), file.Close()
	}
	if len(changes) == 0 {
		path, _ := collectionGenerationFiles(collectionSpacePath(c.config.Path, space.Spec.ID), space.Generation)
		return stageCollectionUnchangedBase(staging, path)
	}
	if err := vectors.(vectorBatchTransaction).applyVectorBatch(changes, func() error { return nil }); err != nil {
		return "", err
	}
	if u, ok := vectors.(*usearchVectorIndex); ok {
		for id := range u.manifest.IDs {
			if _, live := m.Revisions[Identifier(id)]; !live {
				delete(u.manifest.IDs, id)
			}
		}
		m.Native = &u.manifest
		return usearchFieldPath(staging, space.Spec.Field), nil
	}
	return filepath.Join(staging, "index.flat"), nil
}

func stageCollectionUnchangedBase(staging, path string) (string, error) {
	source, err := os.Open(path) // #nosec G703
	if err != nil {
		return "", err
	}
	target, err := os.CreateTemp(staging, "index-*")
	if err != nil {
		return "", errors.Join(err, source.Close())
	}
	_, err = io.Copy(target, source)
	return target.Name(), errors.Join(err, source.Close(), target.Close())
}

func validateCollectionVectorRecords(spec VectorSpaceSpec, records []VectorRecord,
	revisions map[Identifier]string) (map[Identifier]bool, error) {
	seen := make(map[Identifier]bool, len(records))
	var conflicts []Identifier
	for _, r := range records {
		if r.ID == "" || r.Revision == "" || seen[r.ID] {
			return nil, errors.New("invalid vector identity")
		}
		seen[r.ID] = true
		if revisions[r.ID] != r.Revision {
			conflicts = append(conflicts, r.ID)
		}
		if len(r.Vector) != spec.Dims {
			return nil, ErrVectorInvalidDimension
		}
		for _, value := range r.Vector {
			if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
				return nil, ErrVectorInvalidValue
			}
		}
	}
	if len(conflicts) != 0 {
		return nil, &VectorRevisionConflictError{IDs: conflicts}
	}
	return seen, nil
}

func (c *Collection) publishVectors(space collectionSpace, m *collectionVectorMetadata, source string) error {
	dir := collectionSpacePath(c.config.Path, space.Spec.ID)
	indexPath, metadataPath := collectionGenerationFiles(dir, m.Generation)
	if err := syncCollectionFile(source); err != nil {
		return err
	}
	if err := fsatomic.Publish(source, indexPath); err != nil {
		return err
	}
	info, err := os.Stat(indexPath)
	if err != nil {
		return err
	}
	m.IndexSize = info.Size()
	if err := writeCollectionJSON(metadataPath, m); err != nil {
		return err
	}
	if err := c.commitCollectionSpace(space.Spec.ID, func(current *collectionSpace) {
		current.Generation = m.Generation
		current.Generations = append(current.Generations, m.Generation)
		current.DeltaLength, current.DeltaRecords = 0, 0
	}); err != nil {
		return err
	}
	_, c.maintenanceErr = maintainCollection(context.Background(), c.config, c.corpus, space.Spec.ID)
	return nil
}

func (c *Collection) commitCollectionSpace(id string, update func(*collectionSpace)) (retErr error) {
	gate, err := lockCollectionCoordinator(context.Background(), c.config.Path)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, gate.Close()) }()
	// Maintenance may have removed older generations since this space was cached.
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
