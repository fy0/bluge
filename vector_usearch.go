// Copyright (c) 2026 The Bluge Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0

package bluge

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unsafe"

	"github.com/blevesearch/mmap-go"

	"github.com/fy0/bluge/internal/fsatomic"
)

const (
	usearchManifestVersion = uint32(1)
	usearchTempPattern     = ".bluge-usearch-*"
	usearchClosedMessage   = "usearch vector index is closed"
	usearchCompactAction   = "compact"
)

// VectorQuantization selects the native storage type for newly created indexes.
type VectorQuantization string

const (
	VectorQuantizationF32  VectorQuantization = "f32"
	VectorQuantizationF16  VectorQuantization = "f16"
	VectorQuantizationBF16 VectorQuantization = "bf16"
	VectorQuantizationI8   VectorQuantization = "i8"
)

// USearchVectorOptions controls HNSW construction and sidecar maintenance.
// Zero values use the USearch defaults selected by this adapter.
type USearchVectorOptions struct {
	Quantization            VectorQuantization
	Connectivity            int
	ExpansionAdd            int
	ExpansionSearch         int
	CheckpointMaxDeltaOps   int
	CheckpointMaxDeltaBytes int64
	CompactRemovalRatio     float64
}

type USearchHardwareInfo struct {
	Compiled  string
	Available string
}

func defaultUSearchVectorOptions() USearchVectorOptions {
	return USearchVectorOptions{
		Quantization:            VectorQuantizationF32,
		Connectivity:            16,
		ExpansionAdd:            128,
		ExpansionSearch:         64,
		CheckpointMaxDeltaOps:   4096,
		CheckpointMaxDeltaBytes: 32 << 20,
		CompactRemovalRatio:     0.10,
	}
}

func (o USearchVectorOptions) normalized() (USearchVectorOptions, error) {
	defaults := defaultUSearchVectorOptions()
	if o.Quantization == "" {
		o.Quantization = defaults.Quantization
	}
	if usearchQuantization(o.Quantization) == 0 {
		return USearchVectorOptions{}, fmt.Errorf("unsupported usearch quantization %q", o.Quantization)
	}
	if o.Connectivity == 0 {
		o.Connectivity = defaults.Connectivity
	}
	if o.ExpansionAdd == 0 {
		o.ExpansionAdd = defaults.ExpansionAdd
	}
	if o.ExpansionSearch == 0 {
		o.ExpansionSearch = defaults.ExpansionSearch
	}
	if o.Connectivity < 2 || o.ExpansionAdd < 1 || o.ExpansionSearch < 1 {
		return USearchVectorOptions{}, fmt.Errorf("usearch HNSW options must be positive")
	}
	if o.CheckpointMaxDeltaOps < 0 || o.CheckpointMaxDeltaBytes < 0 {
		return USearchVectorOptions{}, errors.New("usearch checkpoint delta limits must not be negative")
	}
	if o.CompactRemovalRatio < 0 || o.CompactRemovalRatio > 1 || math.IsNaN(o.CompactRemovalRatio) {
		return USearchVectorOptions{}, errors.New("usearch compact removal ratio must be between 0 and 1")
	}
	if o.CheckpointMaxDeltaOps == 0 {
		o.CheckpointMaxDeltaOps = defaults.CheckpointMaxDeltaOps
	}
	if o.CheckpointMaxDeltaBytes == 0 {
		o.CheckpointMaxDeltaBytes = defaults.CheckpointMaxDeltaBytes
	}
	if o.CompactRemovalRatio == 0 {
		o.CompactRemovalRatio = defaults.CompactRemovalRatio
	}
	return o, nil
}

type USearchVectorBackend struct {
	path        string
	libraryPath string
	options     USearchVectorOptions
}

func NewUSearchVectorBackend(path string) *USearchVectorBackend {
	return &USearchVectorBackend{
		path:    path,
		options: defaultUSearchVectorOptions(),
	}
}

func NewUSearchVectorBackendWithLibrary(path, libraryPath string) *USearchVectorBackend {
	backend := NewUSearchVectorBackend(path)
	backend.libraryPath = libraryPath
	return backend
}

func NewUSearchVectorBackendWithOptions(path string, options USearchVectorOptions) *USearchVectorBackend {
	return &USearchVectorBackend{path: path, options: options}
}

// WithLibraryPath returns a copy configured to load libraryPath.
func (b *USearchVectorBackend) WithLibraryPath(libraryPath string) *USearchVectorBackend {
	copy := *b
	copy.libraryPath = libraryPath
	return &copy
}

func (b *USearchVectorBackend) Name() string { return vectorBackendUSearchName }

func (b *USearchVectorBackend) Open(_ Config) (VectorIndex, error) {
	return b.open(false)
}

func (b *USearchVectorBackend) openReadOnly(_ Config) (VectorIndex, error) {
	return b.open(true)
}

func (b *USearchVectorBackend) open(readOnly bool) (VectorIndex, error) {
	if b.path == "" {
		return nil, errors.New("usearch vector backend requires a sidecar directory")
	}
	options, err := b.options.normalized()
	if err != nil {
		return nil, err
	}
	api, err := loadUSearchAPI(b.libraryPath)
	if err != nil {
		return nil, err
	}
	openIndex := openUSearchVectorIndex
	if readOnly {
		openIndex = openUSearchVectorIndexReadOnly
	}
	u, err := openIndex(api, b.path, options)
	if err != nil {
		return nil, err
	}
	return u, nil
}

func (b *USearchVectorBackend) HardwareAcceleration() (USearchHardwareInfo, error) {
	api, err := loadUSearchAPI(b.libraryPath)
	if err != nil {
		return USearchHardwareInfo{}, err
	}
	probe := api.(usearchHardwareAPI)
	return USearchHardwareInfo{
		Compiled:  probe.hardwareAccelerationCompiled(),
		Available: probe.hardwareAccelerationAvailable(),
	}, nil
}

type usearchHardwareAPI interface {
	hardwareAccelerationCompiled() string
	hardwareAccelerationAvailable() string
}

const (
	usearchBatchTargetFloats = 1 << 20
	usearchBatchMaxRows      = 4096
	usearchNativeFailed      = "native operation failed"
)

type usearchBatchAdder struct {
	api        usearchNativeAPI
	handle     unsafe.Pointer
	dimensions int
	keys       []uint64
	vectors    []float32
}

func newUSearchBatchAdder(api usearchNativeAPI, handle unsafe.Pointer,
	dimensions int) *usearchBatchAdder {
	rows := max(1, min(usearchBatchTargetFloats/dimensions, usearchBatchMaxRows))
	return &usearchBatchAdder{
		api:        api,
		handle:     handle,
		dimensions: dimensions,
		keys:       make([]uint64, 0, rows),
		vectors:    make([]float32, 0, rows*dimensions),
	}
}

func (b *usearchBatchAdder) Add(key uint64, vector []float32) error {
	if len(b.keys) == cap(b.keys) {
		if err := b.Flush(); err != nil {
			return err
		}
	}
	b.keys = append(b.keys, key)
	b.vectors = append(b.vectors, vector...)
	return nil
}

func (b *usearchBatchAdder) Flush() error {
	if len(b.keys) == 0 {
		return nil
	}
	status := b.api.addBatch(b.handle, b.keys, b.vectors, b.dimensions)
	if err := usearchNativeStatus(b.api, b.handle, status, "add batch"); err != nil {
		return err
	}
	b.keys = b.keys[:0]
	b.vectors = b.vectors[:0]
	return nil
}

type usearchNativeAPI interface {
	create(dimensions uintptr, metric, quantization uint32, connectivity, expansionAdd, expansionSearch uintptr) unsafe.Pointer
	open(path string) unsafe.Pointer
	// The caller keeps data alive and unchanged until destroy returns.
	viewBuffer(data []byte) unsafe.Pointer
	destroy(handle unsafe.Pointer)
	dimensions(handle unsafe.Pointer) int
	size(handle unsafe.Pointer) int
	serializedLength(handle unsafe.Pointer) int
	saveBuffer(handle unsafe.Pointer, output []byte) int32
	reserve(handle unsafe.Pointer, capacity int) int32
	add(handle unsafe.Pointer, key uint64, vector []float32) int32
	addBatch(handle unsafe.Pointer, keys []uint64, vectors []float32, dimensions int) int32
	get(handle unsafe.Pointer, key uint64, vector []float32) int32
	remove(handle unsafe.Pointer, key uint64) int32
	removeBatch(handle unsafe.Pointer, keys []uint64) int32
	compact(handle unsafe.Pointer) int32
	save(handle unsafe.Pointer, path string) int32
	search(handle unsafe.Pointer, query []float32, count int, keys []uint64, distances []float32) (int32, int)
	searchFiltered(handle unsafe.Pointer, query []float32, count int, allowedKeys, keys []uint64,
		distances []float32) (int32, int)
	searchExcluded(handle unsafe.Pointer, query []float32, count int, excludedKeys, keys []uint64,
		distances []float32) (int32, int)
	errorMessage(handle unsafe.Pointer) string
}

type usearchManifest struct {
	Version    uint32                     `json:"version"`
	Generation uint64                     `json:"generation,omitempty"`
	DeltaSeq   uint64                     `json:"delta_seq,omitempty"`
	NextKey    uint64                     `json:"next_key"`
	IDs        map[string]uint64          `json:"ids"`
	Fields     map[string]VectorFieldSpec `json:"fields"`
}

type usearchVectorIndex struct {
	api     usearchNativeAPI
	root    string
	options USearchVectorOptions

	mu       sync.RWMutex
	manifest usearchManifest
	reverse  map[uint64]Identifier
	indices  map[string]unsafe.Pointer
	closed   bool

	deltaEnabled        bool
	readOnly            bool
	mappedViews         []usearchMappedView
	deltaFile           *os.File
	deltaSeq            uint64
	deltaOps            int
	deltaBytes          int64
	removedSinceCompact map[string]int
	pendingRecovery     *usearchPendingBatch
	brokenErr           error
}

type usearchMappedView struct {
	mm   mmap.MMap
	file *os.File
}

func (v *usearchMappedView) close() error {
	err := v.mm.Unmap()
	return errors.Join(err, v.file.Close())
}

func newUsearchManifest() usearchManifest {
	return usearchManifest{
		Version: usearchManifestVersion,
		NextKey: 1,
		IDs:     make(map[string]uint64),
		Fields:  make(map[string]VectorFieldSpec),
	}
}

func openUSearchVectorIndex(api usearchNativeAPI, root string,
	options USearchVectorOptions) (*usearchVectorIndex, error) {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("create usearch sidecar directory: %w", err)
	}
	manifest, err := readUsearchManifest(root)
	if err != nil {
		return nil, err
	}
	u, err := loadUSearchVectorIndex(api, root, options, manifest, false)
	if err != nil {
		return nil, err
	}
	if err := cleanupUsearchGenerations(root, manifest.Generation); err != nil {
		return nil, errors.Join(err, u.Close())
	}
	return u, nil
}

func (u *usearchVectorIndex) loadFields() error {
	for rawID, key := range u.manifest.IDs {
		u.reverse[key] = Identifier(rawID)
	}
	for _, field := range sortedMapKeys(u.manifest.Fields) {
		spec := u.manifest.Fields[field]
		handle := u.api.open(usearchGenerationFieldPath(u.root, field, u.manifest.Generation))
		if handle == nil {
			return fmt.Errorf("open usearch field %q: native index could not be opened", field)
		}
		if dimensions := u.api.dimensions(handle); dimensions != spec.Dims {
			u.api.destroy(handle)
			return fmt.Errorf("usearch field %q has %d dimensions, manifest says %d",
				field, dimensions, spec.Dims)
		}
		u.indices[field] = handle
	}
	return nil
}

func (u *usearchVectorIndex) Name() string { return vectorBackendUSearchName }

func (u *usearchVectorIndex) Close() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed {
		return nil
	}
	u.closed = true
	u.destroyLocked()
	var err error
	for i := range u.mappedViews {
		err = errors.Join(err, u.mappedViews[i].close())
	}
	u.mappedViews = nil
	return errors.Join(err, u.closeDelta())
}

func (u *usearchVectorIndex) destroyLocked() {
	for field, handle := range u.indices {
		if handle != nil {
			u.api.destroy(handle)
		}
		delete(u.indices, field)
	}
}

func (u *usearchVectorIndex) vectorFieldSpecs() map[string]VectorFieldSpec {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return maps.Clone(u.manifest.Fields)
}

func (u *usearchVectorIndex) ApplyVectorChanges(changes []VectorChange) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if err := u.checkWritableLocked(); err != nil {
		return err
	}
	if err := validatePublicVectorChanges(changes); err != nil {
		return err
	}
	if u.deltaEnabled {
		return u.applyDeltaChanges(changes, nil)
	}
	return u.applyVectorBatchLocked(changes, func() error { return nil })
}

func (u *usearchVectorIndex) applyVectorBatch(changes []VectorChange, commit func() error) error {
	if len(changes) == 0 {
		u.mu.RLock()
		err := u.checkWritableLocked()
		u.mu.RUnlock()
		if err != nil {
			return err
		}
		return commit()
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.applyVectorBatchLocked(changes, commit)
}

func (u *usearchVectorIndex) applyVectorBatchLocked(changes []VectorChange, commit func() error) error {
	if err := u.checkWritableLocked(); err != nil {
		return err
	}
	if u.deltaEnabled {
		return u.applyDeltaChanges(changes, commit)
	}
	if _, err := mergeVectorFieldSpecs(changes, u.manifest.Fields); err != nil {
		return err
	}
	if err := commit(); err != nil {
		return err
	}
	batches := u.coalesceChanges(changes)
	for _, field := range sortedMapKeys(batches) {
		if err := u.applyFieldChanges(field, batches[field]); err != nil {
			return err
		}
	}
	return writeUsearchManifest(u.root, u.manifest)
}

func (u *usearchVectorIndex) checkVectorReady() error {
	u.mu.RLock()
	defer u.mu.RUnlock()
	return u.checkReadyLocked()
}

func (u *usearchVectorIndex) checkReadyLocked() error {
	if u.closed {
		return errors.New(usearchClosedMessage)
	}
	return u.brokenErr
}

func (u *usearchVectorIndex) checkWritableLocked() error {
	if err := u.checkReadyLocked(); err != nil {
		return err
	}
	if u.readOnly {
		return ErrVectorBackendReadOnly
	}
	if u.pendingRecovery != nil {
		return ErrVectorDrift
	}
	return nil
}

type usearchFieldChanges struct {
	removals  map[uint64]struct{}
	additions map[uint64][]float32
	compact   bool
}

func usearchChangesFor(batches map[string]*usearchFieldChanges, field string) *usearchFieldChanges {
	batch := batches[field]
	if batch == nil {
		batch = &usearchFieldChanges{
			removals: make(map[uint64]struct{}), additions: make(map[uint64][]float32),
		}
		batches[field] = batch
	}
	return batch
}

func (u *usearchVectorIndex) coalesceChanges(changes []VectorChange) map[string]*usearchFieldChanges {
	batches := make(map[string]*usearchFieldChanges)
	firstNewKey := u.manifest.NextKey
	fieldData := make(map[string]bool)
	hasStoredVectors := func(field string) bool {
		if present, checked := fieldData[field]; checked {
			return present
		}
		handle := u.indices[field]
		present := handle != nil && u.api.size(handle) > 0
		fieldData[field] = present
		return present
	}
	for _, change := range changes {
		key, known := u.manifest.IDs[string(change.ID)]
		if change.Delete {
			if known {
				for field := range u.manifest.Fields {
					if change.Field == "" || change.Field == field {
						batch := usearchChangesFor(batches, field)
						delete(batch.additions, key)
						if key < firstNewKey && hasStoredVectors(field) {
							batch.removals[key] = struct{}{}
							batch.compact = true
						}
					}
				}
			}
			continue
		}
		if !known {
			key = u.manifest.NextKey
			u.manifest.NextKey++
			u.manifest.IDs[string(change.ID)] = key
			u.reverse[key] = change.ID
		}
		u.manifest.Fields[change.Field] = VectorFieldSpec{
			Name: change.Field, Dims: len(change.Vector), Similarity: change.Similarity,
		}
		batch := usearchChangesFor(batches, change.Field)
		if known && key < firstNewKey && hasStoredVectors(change.Field) {
			batch.removals[key] = struct{}{}
		}
		batch.additions[key] = change.Vector
	}
	return batches
}

func (u *usearchVectorIndex) applyFieldChanges(field string, batch *usearchFieldChanges) error {
	handle := u.indices[field]
	spec := u.manifest.Fields[field]
	if handle == nil {
		handle = u.api.create(uintptr(spec.Dims), usearchMetric(spec.Similarity), usearchQuantization(u.options.Quantization),
			uintptr(u.options.Connectivity), uintptr(u.options.ExpansionAdd), uintptr(u.options.ExpansionSearch))
		if handle == nil {
			return fmt.Errorf("create usearch field %q failed", field)
		}
		u.indices[field] = handle
	}
	if err := u.applyFieldRemovals(field, handle, batch); err != nil {
		return err
	}
	if err := u.applyFieldAdditions(handle, spec.Dims, batch.additions); err != nil {
		return err
	}
	if u.deltaEnabled {
		return nil
	}
	return u.persistField(field, handle)
}

func (u *usearchVectorIndex) applyFieldRemovals(field string, handle unsafe.Pointer, batch *usearchFieldChanges) error {
	if len(batch.removals) == 0 {
		return nil
	}
	var liveBefore int
	if u.deltaEnabled {
		liveBefore = u.api.size(handle)
	}
	if err := u.nativeStatus(handle, u.api.removeBatch(handle, sortedMapKeys(batch.removals)), "remove batch"); err != nil {
		return err
	}
	if u.deltaEnabled {
		u.removedSinceCompact[field] += liveBefore - u.api.size(handle)
	} else if batch.compact {
		return u.nativeStatus(handle, u.api.compact(handle), usearchCompactAction)
	}
	return nil
}

func (u *usearchVectorIndex) applyFieldAdditions(handle unsafe.Pointer, dims int, additions map[uint64][]float32) error {
	if len(additions) == 0 {
		return nil
	}
	if err := u.nativeStatus(handle, u.api.reserve(handle, u.api.size(handle)+len(additions)), "reserve batch"); err != nil {
		return err
	}
	adder := newUSearchBatchAdder(u.api, handle, dims)
	for _, key := range sortedMapKeys(additions) {
		if err := adder.Add(key, additions[key]); err != nil {
			return err
		}
	}
	return adder.Flush()
}

func sortedMapKeys[K interface{ ~string | ~uint64 }, V any](values map[K]V) []K {
	keys := make([]K, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func (u *usearchVectorIndex) nativeStatus(handle unsafe.Pointer, status int32, operation string) error {
	return usearchNativeStatus(u.api, handle, status, operation)
}

func usearchNativeStatus(api usearchNativeAPI, handle unsafe.Pointer,
	status int32, operation string) error {
	if status == 0 {
		return nil
	}
	message := api.errorMessage(handle)
	if message == "" {
		message = usearchNativeFailed
	}
	return fmt.Errorf("usearch %s: %s", operation, message)
}

func usearchMetric(similarity VectorSimilarity) uint32 {
	switch similarity {
	case VectorL2:
		return 1
	case VectorDot:
		return 2
	case VectorCosine:
		return 3
	default:
		return 0
	}
}

func usearchQuantization(quantization VectorQuantization) uint32 {
	switch quantization {
	case VectorQuantizationF32:
		return 1
	case VectorQuantizationF16:
		return 2
	case VectorQuantizationBF16:
		return 3
	case VectorQuantizationI8:
		return 4
	default:
		return 0
	}
}

func (u *usearchVectorIndex) Search(field string, query []float32, k int, filter Query) ([]VectorHit, error) {
	if filter != nil {
		return nil, ErrVectorFilterUnsupported
	}
	return u.SearchCandidates(field, query, k, nil)
}

func (u *usearchVectorIndex) SearchCandidates(field string, query []float32, k int,
	allowed map[Identifier]struct{}) ([]VectorHit, error) {
	if err := validateVectorQuery(query, k); err != nil {
		return nil, err
	}
	return u.searchVectorCandidates(field, query, k, allowed)
}

func (u *usearchVectorIndex) searchVectorCandidates(field string, query []float32, k int,
	allowed map[Identifier]struct{}) ([]VectorHit, error) {
	return u.searchVectorKeys(field, query, k, allowed, nil)
}

func (u *usearchVectorIndex) searchVectorExcluded(field string, query []float32, k int,
	excluded map[Identifier]struct{}) ([]VectorHit, error) {
	return u.searchVectorKeys(field, query, k, nil, excluded)
}

func (u *usearchVectorIndex) searchVectorKeys(field string, query []float32, k int,
	allowed, excluded map[Identifier]struct{}) ([]VectorHit, error) {
	u.mu.RLock()
	defer u.mu.RUnlock()
	if err := u.checkReadyLocked(); err != nil {
		return nil, err
	}
	spec, ok := u.manifest.Fields[field]
	handle := u.indices[field]
	if !ok || handle == nil || u.api.size(handle) == 0 {
		return nil, fmt.Errorf("%w: %q", ErrVectorFieldNotFound, field)
	}
	if spec.Dims != len(query) {
		return nil, fmt.Errorf("%w: field %q has %d dimensions, got %d",
			ErrVectorInvalidDimension, field, spec.Dims, len(query))
	}
	allowedKeys := u.sortedNativeKeys(allowed)
	if allowed != nil && len(allowedKeys) == 0 {
		return []VectorHit{}, nil
	}
	excludedKeys := u.sortedNativeKeys(excluded)
	if len(excludedKeys) != 0 && len(excludedKeys) == len(u.manifest.IDs) {
		return []VectorHit{}, nil
	}
	search := searchUSearch
	if len(excludedKeys) != 0 {
		search, allowedKeys = searchUSearchExcluded, excludedKeys
	}
	keys, distances, err := search(u.api, handle, query, k, allowedKeys)
	if err != nil {
		return nil, err
	}
	return u.vectorHits(spec.Similarity, keys, distances), nil
}

func (u *usearchVectorIndex) sortedNativeKeys(ids map[Identifier]struct{}) []uint64 {
	if len(ids) == 0 {
		return nil
	}
	keys := make([]uint64, 0, len(ids))
	for id := range ids {
		if key, exists := u.manifest.IDs[string(id)]; exists {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return keys
}

func (u *usearchVectorIndex) vectorHits(similarity VectorSimilarity, keys []uint64, distances []float32) []VectorHit {
	hits := make([]VectorHit, 0, len(keys))
	for i := range keys {
		id, exists := u.reverse[keys[i]]
		if !exists {
			continue
		}
		hits = append(hits, VectorHit{
			ID:    id,
			Score: usearchScore(similarity, float64(distances[i])),
		})
	}
	slices.SortFunc(hits, func(left, right VectorHit) int {
		if order := cmp.Compare(right.Score, left.Score); order != 0 {
			return order
		}
		return cmp.Compare(left.ID, right.ID)
	})
	return hits
}

func searchUSearch(api usearchNativeAPI, handle unsafe.Pointer, query []float32, count int,
	allowedKeys []uint64) ([]uint64, []float32, error) {
	return searchUSearchWithKeys(api, handle, query, count, allowedKeys, nil)
}

func searchUSearchExcluded(api usearchNativeAPI, handle unsafe.Pointer, query []float32, count int,
	excludedKeys []uint64) ([]uint64, []float32, error) {
	return searchUSearchWithKeys(api, handle, query, count, nil, excludedKeys)
}

func searchUSearchWithKeys(api usearchNativeAPI, handle unsafe.Pointer, query []float32, count int,
	allowedKeys, excludedKeys []uint64) ([]uint64, []float32, error) {
	keys, distances := make([]uint64, count), make([]float32, count)
	var status int32
	var found int
	switch {
	case len(excludedKeys) != 0:
		status, found = api.searchExcluded(handle, query, count, excludedKeys, keys, distances)
	case allowedKeys != nil:
		status, found = api.searchFiltered(handle, query, count, allowedKeys, keys, distances)
	default:
		status, found = api.search(handle, query, count, keys, distances)
	}
	if err := usearchNativeStatus(api, handle, status, "search"); err != nil {
		return nil, nil, err
	}
	return keys[:found], distances[:found], nil
}

func usearchScore(similarity VectorSimilarity, distance float64) float64 {
	switch similarity {
	case VectorL2:
		return -distance
	case VectorDot, VectorCosine:
		// USearch represents these metrics as 1 - similarity.
		return 1 - distance
	default:
		return math.Inf(-1)
	}
}

func (u *usearchVectorIndex) persistField(field string, handle unsafe.Pointer) error {
	return u.persistFieldAt(usearchFieldPath(u.root, field), handle, fsatomic.Replace)
}

func (u *usearchVectorIndex) persistFieldAt(path string, handle unsafe.Pointer, publish func(string, string) error) error {
	tmp, err := os.CreateTemp(u.root, usearchTempPattern)
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	defer os.Remove(tmpName)
	if err := u.nativeStatus(handle, u.api.save(handle, tmpName), "save"); err != nil {
		return err
	}
	if err := syncCollectionFile(tmpName); err != nil {
		return err
	}
	return publish(tmpName, path)
}

func usearchManifestPath(root string) string {
	return filepath.Join(root, "metadata.json")
}

func usearchFieldPath(root, field string) string {
	return filepath.Join(root, usearchFieldFilePrefix+escapeUsearchField(field)+usearchFieldFileSuffix)
}

func escapeUsearchField(field string) string {
	var name strings.Builder
	const hex = "0123456789abcdef"
	for i := 0; i < len(field); i++ {
		c := field[i]
		if c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' {
			name.WriteByte(c)
		} else {
			name.WriteByte('%')
			name.WriteByte(hex[c>>4])
			name.WriteByte(hex[c&15])
		}
	}
	return name.String()
}

func readUsearchManifest(root string) (usearchManifest, error) {
	data, err := os.ReadFile(usearchManifestPath(root))
	if os.IsNotExist(err) {
		return newUsearchManifest(), nil
	}
	if err != nil {
		return usearchManifest{}, err
	}
	return decodeUsearchManifest(data)
}

func decodeUsearchManifest(data []byte) (usearchManifest, error) {
	var manifest usearchManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return usearchManifest{}, fmt.Errorf("decode usearch manifest: %w", err)
	}
	if manifest.Version != usearchManifestVersion {
		return usearchManifest{}, fmt.Errorf("unsupported usearch manifest version %d", manifest.Version)
	}
	return manifest, nil
}

func writeUsearchManifest(root string, manifest usearchManifest) error {
	if manifest.Generation != 0 {
		return writeUsearchCheckpointManifest(root, manifest)
	}
	return replaceCollectionJSON(usearchManifestPath(root), manifest)
}
