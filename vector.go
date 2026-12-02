// Copyright (c) 2026 The Bluge Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0

package bluge

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"sync"
	"sync/atomic"

	"github.com/fy0/bluge/index"
	"github.com/fy0/bluge/segment"
)

var ErrVectorUnsupported = errors.New("vector search is not enabled")

var (
	ErrVectorFieldNotFound     = errors.New("vector field not found")
	ErrVectorInvalidDimension  = errors.New("invalid dimension")
	ErrVectorInvalidK          = errors.New("invalid k")
	ErrVectorInvalidValue      = errors.New("vector contains NaN or infinity")
	ErrVectorInvalidField      = errors.New("invalid vector field")
	ErrVectorFilterUnsupported = errors.New("vector filter unsupported")
	ErrVectorPreparedFilter    = errors.New("invalid prepared filter")
)

type VectorSimilarity = segment.VectorSimilarity

const (
	VectorL2     VectorSimilarity = "l2_norm"
	VectorDot    VectorSimilarity = "dot_product"
	VectorCosine VectorSimilarity = "cosine"
)

const (
	vectorBackendUnsupportedName = "unsupported"
	vectorBackendUSearchName     = "usearch"
)

type VectorFieldSpec struct {
	Name       string
	Dims       int
	Similarity VectorSimilarity
}

type VectorHit struct {
	ID    Identifier
	Score float64
	// Number is a document number valid only within this Reader snapshot. Zero is valid when HasNumber is true.
	Number    uint64
	HasNumber bool
}

type VectorIndex interface {
	Search(field string, query []float32, k int, filter Query) ([]VectorHit, error)
	Close() error
}

type VectorChange struct {
	ID         Identifier
	Field      string
	Vector     []float32
	Similarity VectorSimilarity
	Delete     bool
}

func validatePublicVectorChanges(changes []VectorChange) error {
	for _, change := range changes {
		if change.ID == "" {
			return errors.New("empty vector ID")
		}
		if !change.Delete {
			if err := validateVectorChange(change); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateVectorChange(change VectorChange) error {
	if change.Field == "" {
		return ErrVectorInvalidField
	}
	if len(change.Vector) == 0 || uint64(len(change.Vector)) > math.MaxUint32 {
		return ErrVectorInvalidDimension
	}
	if !validVectorSimilarity(change.Similarity) {
		return fmt.Errorf("%w: unsupported similarity %q", ErrVectorInvalidField, change.Similarity)
	}
	return validateVectorValues(change.Vector)
}

func validVectorSimilarity(similarity VectorSimilarity) bool {
	return similarity == VectorL2 || similarity == VectorDot || similarity == VectorCosine
}

func validateVectorQuery(query []float32, k int) error {
	if k <= 0 {
		return ErrVectorInvalidK
	}
	return validateVectorValues(query)
}

func validateVectorValues(vector []float32) error {
	for _, value := range vector {
		if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
			return ErrVectorInvalidValue
		}
	}
	return nil
}

type VectorCandidateSearcher interface {
	SearchCandidates(field string, query []float32, k int,
		allowed map[Identifier]struct{}) ([]VectorHit, error)
}

type vectorCandidateExecutor interface {
	searchVectorCandidates(field string, query []float32, k int,
		allowed map[Identifier]struct{}) ([]VectorHit, error)
}

func searchVectorCandidates(index VectorIndex, field string, query []float32, k int,
	allowed map[Identifier]struct{}) ([]VectorHit, error) {
	if executor, ok := index.(vectorCandidateExecutor); ok {
		return executor.searchVectorCandidates(field, query, k, allowed)
	}
	return index.(VectorCandidateSearcher).SearchCandidates(field, query, k, allowed)
}

type vectorDocumentCandidateSearcher interface {
	searchDocumentCandidates(field string, query []float32, k int,
		allowed []uint64) ([]VectorHit, error)
}

type VectorBackend interface {
	Name() string
	Open(config Config) (VectorIndex, error)
}

type segmentVectorBackend interface {
	VectorBackend
	segment.VectorSegmentBackend
	OpenSnapshot(*index.Snapshot) (VectorIndex, error)
	VectorFieldSpecs(*index.Snapshot) (map[string]VectorFieldSpec, error)
}

func (config Config) WithVectorBackend(backend VectorBackend) Config {
	config.VectorBackend = backend
	options := segment.BuildOptions{}
	if embedded, ok := backend.(segmentVectorBackend); ok {
		options.VectorBackend = embedded
	}
	config.indexConfig = config.indexConfig.WithSegmentOptions(options)
	return config
}

type vectorState struct {
	mu       sync.Mutex
	closed   atomic.Bool
	fields   map[string]VectorFieldSpec
	embedded segmentVectorBackend
}

func openVectorCoordinator(config Config) (*vectorState, error) {
	embedded, err := configuredSegmentVectorBackend(config.VectorBackend)
	if err != nil {
		return nil, err
	}
	return &vectorState{embedded: embedded, fields: make(map[string]VectorFieldSpec)}, nil
}

func configuredSegmentVectorBackend(backend VectorBackend) (segmentVectorBackend, error) {
	switch backend := backend.(type) {
	case nil, unsupportedVectorBackend:
		return nil, nil
	case segmentVectorBackend:
		return backend, nil
	default:
		return nil, ErrVectorUnsupported
	}
}

func openVectorSnapshot(backend segmentVectorBackend, snapshot *index.Snapshot) (VectorIndex, error) {
	if backend == nil {
		return nil, nil
	}
	return backend.OpenSnapshot(snapshot)
}

func mergeVectorFieldSpecs(changes []VectorChange, fields map[string]VectorFieldSpec) (map[string]VectorFieldSpec, error) {
	next := maps.Clone(fields)
	for _, change := range changes {
		if change.Delete {
			continue
		}
		spec := VectorFieldSpec{Name: change.Field, Dims: len(change.Vector), Similarity: change.Similarity}
		if prior, ok := next[change.Field]; ok {
			if prior.Dims != spec.Dims {
				return nil, ErrVectorInvalidDimension
			}
			if prior.Similarity != spec.Similarity {
				return nil, ErrVectorInvalidField
			}
		}
		next[change.Field] = spec
	}
	return next, nil
}

func (v *vectorState) initialize(writer *index.Writer) error {
	if v.embedded == nil {
		return nil
	}
	snapshot, err := writer.Reader()
	if err != nil {
		return err
	}
	defer func() { _ = snapshot.Close() }()
	v.fields, err = v.embedded.VectorFieldSpecs(snapshot)
	return err
}

func (v *vectorState) batch(batch *index.Batch, commit func() error) error {
	if v.embedded != nil {
		v.mu.Lock()
		defer v.mu.Unlock()
	}
	if v.closed.Load() {
		return segment.ErrClosed
	}
	if v.embedded == nil {
		hasVectors, err := batchContainsVectors(batch)
		if hasVectors {
			return ErrVectorUnsupported
		}
		if err != nil {
			return err
		}
		return commit()
	}
	changes, err := vectorChangesForBatch(batch)
	if err != nil {
		return err
	}
	if err := validatePublicVectorChanges(changes); err != nil {
		return err
	}
	if len(changes) == 0 {
		return commit()
	}
	fields, err := mergeVectorFieldSpecs(changes, v.fields)
	if err != nil {
		return err
	}
	if err := commit(); err != nil {
		return err
	}
	v.fields = fields
	return nil
}

func (v *vectorState) reader(writer *index.Writer) (*index.Snapshot, VectorIndex, error) {
	if v.embedded != nil {
		v.mu.Lock()
		defer v.mu.Unlock()
	}
	if v.closed.Load() {
		return nil, nil, segment.ErrClosed
	}
	text, err := writer.Reader()
	if err != nil {
		return nil, nil, err
	}
	vector, err := openVectorSnapshot(v.embedded, text)
	if err != nil {
		_ = text.Close()
		return nil, nil, err
	}
	return text, vector, nil
}

func (v *vectorState) close() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.closed.Store(true)
}
