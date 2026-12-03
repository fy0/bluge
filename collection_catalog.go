// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package bluge

import (
	"fmt"
	"path/filepath"
)

func writeCollectionSpace(dir string, space *collectionSpace) error {
	return replaceCollectionJSON(filepath.Join(dir, "spec.json"), space)
}

func newCollectionSpace(config CollectionConfig, corpus string, spec VectorSpaceSpec) collectionSpace {
	space := collectionSpace{Version: collectionFormatVersion, CorpusID: corpus, Spec: spec,
		Storage: spec.Storage, Quantization: spec.Quantization, NextPartID: 1, Generations: []collectionGenerationState{}}
	if space.Storage == "" {
		space.Storage = config.VectorStorage
	}
	if space.Storage == vectorBackendUSearchName && space.Quantization == "" {
		space.Quantization = config.USearchOptions.Quantization
	}
	return space
}

func (space collectionSpace) flatQuantization() VectorQuantization {
	if space.Storage == vectorBackendFlatName {
		return space.Quantization
	}
	return ""
}

func (space collectionSpace) validateStorage() error {
	switch space.Storage {
	case vectorBackendFlatName:
		if !validFlatQuantization(space.Quantization) {
			return fmt.Errorf("flat vector storage does not support quantization %q", space.Quantization)
		}
		if space.Spec.FlatThreshold != 0 {
			return fmt.Errorf("flat vector storage does not support a flat threshold")
		}
	case vectorBackendUSearchName:
		if usearchQuantization(space.Quantization) == 0 {
			return fmt.Errorf("unsupported usearch quantization %q", space.Quantization)
		}
		if !validUSearchQuantizationForSimilarity(space.Quantization, space.Spec.Similarity) {
			return fmt.Errorf("usearch quantization %q does not support similarity %q", space.Quantization, space.Spec.Similarity)
		}
	default:
		return fmt.Errorf("unsupported vector space storage %q", space.Storage)
	}
	if quantization := space.Spec.RescoreQuantization; quantization != "" {
		if space.Storage != vectorBackendUSearchName {
			return fmt.Errorf("rescore quantization requires usearch vector storage")
		}
		if !validFlatQuantization(quantization) {
			return fmt.Errorf("unsupported rescore quantization %q", quantization)
		}
	} else if space.Spec.RescoreOversample != 0 {
		return fmt.Errorf("rescore oversample requires rescore quantization")
	}
	if (space.Spec.Storage != "" && space.Spec.Storage != space.Storage) ||
		(space.Spec.Quantization != "" && space.Spec.Quantization != space.Quantization) {
		return fmt.Errorf("vector space storage or quantization differs from its specification")
	}
	return nil
}

func validateCollectionCatalog(space collectionSpace) error {
	if err := space.Spec.validate(); err != nil {
		return fmt.Errorf("%w: vector space specification: %w", ErrCollectionCorrupt, err)
	}
	if err := space.validateStorage(); err != nil {
		return fmt.Errorf("%w: %w", ErrCollectionCorrupt, err)
	}
	if space.Generations == nil || space.NextPartID == 0 {
		return fmt.Errorf("%w: missing generations or next part ID", ErrCollectionCorrupt)
	}
	var previous uint64
	refs := make(map[uint64]collectionPartRef)
	for _, generation := range space.Generations {
		if generation.ID <= previous {
			return fmt.Errorf("%w: unordered generations", ErrCollectionCorrupt)
		}
		previous = generation.ID
		if err := validateCollectionGeneration(space, generation, refs); err != nil {
			return err
		}
	}
	return nil
}

func validateCollectionGeneration(space collectionSpace, g collectionGenerationState, refs map[uint64]collectionPartRef) error {
	if g.DeltaLength < 0 || g.DeltaRecords < 0 || (g.DeltaLength == 0) != (g.DeltaRecords == 0) ||
		(g.DeltaLength > 0 && g.DeltaLength < int64(len(collectionDeltaHeader)+collectionDeltaFrameHead+4)) {
		return fmt.Errorf("%w: invalid vector delta state", ErrCollectionCorrupt)
	}
	if g.Parts == nil {
		return fmt.Errorf("%w: missing generation parts", ErrCollectionCorrupt)
	}
	var previous uint64
	for _, ref := range g.Parts {
		if !validCollectionPartRef(space, ref, previous) {
			return fmt.Errorf("%w: invalid collection part reference %d", ErrCollectionCorrupt, ref.ID)
		}
		previous = ref.ID
		if old, ok := refs[ref.ID]; ok && old != ref {
			return fmt.Errorf("%w: inconsistent shared part reference %d", ErrCollectionCorrupt, ref.ID)
		}
		refs[ref.ID] = ref
	}
	return nil
}

func validCollectionPartRef(space collectionSpace, ref collectionPartRef, previous uint64) bool {
	rescore := ref.Format == vectorBackendUSearchName && space.Spec.RescoreQuantization != ""
	validFormat := ref.Format == vectorBackendFlatName ||
		(ref.Format == vectorBackendUSearchName && space.Storage != vectorBackendFlatName)
	return ref.ID > previous && ref.ID < space.NextPartID && ref.Count > 0 && ref.VecSize > 0 &&
		ref.MetaSize >= collectionMetaHeader && ref.RescoreSize >= 0 && (ref.RescoreSize > 0) == rescore && validFormat
}
