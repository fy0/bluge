// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package bluge

import (
	"fmt"
	"os"
	"path/filepath"
)

func writeCollectionSpace(dir string, space *collectionSpace) error {
	return replaceCollectionJSON(filepath.Join(dir, "spec.json"), space)
}

func newCollectionSpace(config CollectionConfig, corpus string, spec VectorSpaceSpec) collectionSpace {
	space := collectionSpace{Version: collectionFormatVersion, CorpusID: corpus, Spec: spec,
		Storage: spec.Storage, Quantization: spec.Quantization, Generations: []uint64{}}
	if space.Storage == "" {
		space.Storage = config.VectorStorage
	}
	if space.Storage == vectorBackendUSearchName && space.Quantization == "" {
		space.Quantization = config.USearchOptions.Quantization
	}
	return space
}

func (space collectionSpace) validateStorage() error {
	switch space.Storage {
	case vectorBackendFlatName:
		if space.Quantization != "" {
			return fmt.Errorf("flat vector storage does not support quantization %q", space.Quantization)
		}
	case vectorBackendUSearchName:
		if usearchQuantization(space.Quantization) == 0 {
			return fmt.Errorf("unsupported usearch quantization %q", space.Quantization)
		}
	default:
		return fmt.Errorf("unsupported vector space storage %q", space.Storage)
	}
	if (space.Spec.Storage != "" && space.Spec.Storage != space.Storage) ||
		(space.Spec.Quantization != "" && space.Spec.Quantization != space.Quantization) {
		return fmt.Errorf("vector space storage or quantization differs from its specification")
	}
	return nil
}

func validateCollectionCatalog(dir string, space collectionSpace) error {
	if err := space.Spec.validate(); err != nil {
		return fmt.Errorf("%w: vector space specification: %w", ErrCollectionCorrupt, err)
	}
	if err := space.validateStorage(); err != nil {
		return fmt.Errorf("%w: %w", ErrCollectionCorrupt, err)
	}
	if space.DeltaLength < 0 || space.DeltaRecords < 0 || (space.DeltaLength == 0) != (space.DeltaRecords == 0) ||
		(space.Generation == 0 && space.DeltaLength != 0) {
		return fmt.Errorf("%w: invalid vector delta state", ErrCollectionCorrupt)
	}
	return collectionCatalogGenerations(dir, space)
}

func collectionCatalogGenerations(dir string, space collectionSpace) error {
	if space.Generations == nil {
		return fmt.Errorf("%w: missing generations", ErrCollectionCorrupt)
	}
	var previous uint64
	for _, generation := range space.Generations {
		if generation <= previous {
			return fmt.Errorf("%w: unordered generations", ErrCollectionCorrupt)
		}
		previous = generation
		indexPath, metadataPath := collectionGenerationFiles(dir, generation)
		for _, path := range []string{indexPath, metadataPath} {
			info, err := os.Stat(path)
			if err != nil {
				return fmt.Errorf("%w: %w", ErrCollectionCorrupt, err)
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("%w: non-file payload", ErrCollectionCorrupt)
			}
		}
	}
	if space.DeltaLength == 0 {
		return nil
	}
	info, err := os.Stat(collectionDeltaPath(dir, space.Generation)) // #nosec G703
	if err != nil {
		return fmt.Errorf("%w: stat vector delta: %w", ErrCollectionCorrupt, err)
	}
	return validateCollectionDeltaFile(info, space.DeltaLength)
}
