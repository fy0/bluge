// Copyright (c) 2026 The Bluge Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0

package bluge

import (
	"fmt"
	"math"
	"slices"
	"unsafe"
)

const (
	usearchLibraryPathEnv = "BLUGE_USEARCH_LIBRARY_PATH"
	usearchABIVersion     = 5
	usearchTempPattern    = ".bluge-usearch-*"
	usearchCompactAction  = "compact"
)

// VectorQuantization selects the storage encoding for vectors.
type VectorQuantization string

const (
	VectorQuantizationF32  VectorQuantization = "f32"
	VectorQuantizationF16  VectorQuantization = "f16"
	VectorQuantizationBF16 VectorQuantization = "bf16"
	VectorQuantizationI8   VectorQuantization = "i8"
	VectorQuantizationE5M2 VectorQuantization = "e5m2"
	VectorQuantizationB1   VectorQuantization = "b1"
	VectorQuantizationSQ8  VectorQuantization = "sq8"
)

func validFlatQuantization(quantization VectorQuantization) bool {
	return quantization == "" || quantization == VectorQuantizationF32 || quantization == VectorQuantizationSQ8
}

// USearchVectorOptions controls HNSW construction.
// Zero values use the USearch defaults selected by this adapter.
type USearchVectorOptions struct {
	Quantization    VectorQuantization
	Connectivity    int
	ExpansionAdd    int
	ExpansionSearch int
}

type USearchHardwareInfo struct {
	Compiled  string
	Available string
}

func defaultUSearchVectorOptions() USearchVectorOptions {
	return USearchVectorOptions{
		Quantization:    VectorQuantizationF32,
		Connectivity:    16,
		ExpansionAdd:    128,
		ExpansionSearch: 64,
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
	return o, nil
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

func sortedMapKeys[K interface{ ~string | ~uint64 }, V any](values map[K]V) []K {
	keys := make([]K, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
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
	case VectorQuantizationE5M2:
		return 5
	case VectorQuantizationB1:
		return 6
	default:
		return 0
	}
}

func validUSearchQuantizationForSimilarity(quantization VectorQuantization, similarity VectorSimilarity) bool {
	return usearchQuantization(quantization) != 0 && validVectorSimilarity(similarity) &&
		(quantization != VectorQuantizationB1 || similarity == VectorCosine)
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
