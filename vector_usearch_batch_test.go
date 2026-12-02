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
	"io"
	"math"
	"os"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/fy0/bluge/index"
	segment "github.com/fy0/bluge/segment"
)

type fakeUSearchHandle struct {
	dimensions int
	metric     uint32
	vectors    map[uint64][]float32
}

type fakeUSearchDiskIndex struct {
	Dimensions int
	Metric     uint32
	Vectors    map[uint64][]float32
}

type fakeUSearchAPI struct {
	mu                sync.Mutex
	calls             atomic.Int64
	addBatchKeys      [][]uint64
	removeBatchKeys   [][]uint64
	reserveCapacity   []int
	compactCalls      int
	saveCalls         int
	singleAddCalls    int
	singleRemoveCalls int
	saveErr           int
	addErr            bool
	compactErr        bool
}

func (f *fakeUSearchAPI) create(dimensions uintptr, metric, _ uint32, _, _, _ uintptr) unsafe.Pointer {
	f.calls.Add(1)
	handle := &fakeUSearchHandle{
		dimensions: int(dimensions),
		metric:     metric,
		vectors:    make(map[uint64][]float32),
	}
	return unsafe.Pointer(handle)
}

func (f *fakeUSearchAPI) open(path string) unsafe.Pointer {
	f.calls.Add(1)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var saved fakeUSearchDiskIndex
	if err := json.Unmarshal(data, &saved); err != nil {
		return nil
	}
	return unsafe.Pointer(&fakeUSearchHandle{dimensions: saved.Dimensions, metric: saved.Metric, vectors: saved.Vectors})
}

func (f *fakeUSearchAPI) viewBuffer([]byte) unsafe.Pointer { return nil }
func (f *fakeUSearchAPI) destroy(unsafe.Pointer)           { f.calls.Add(1) }

func (f *fakeUSearchAPI) dimensions(handle unsafe.Pointer) int {
	f.calls.Add(1)
	return (*fakeUSearchHandle)(handle).dimensions
}

func (f *fakeUSearchAPI) size(handle unsafe.Pointer) int {
	f.calls.Add(1)
	return len((*fakeUSearchHandle)(handle).vectors)
}

func (f *fakeUSearchAPI) serializedLength(unsafe.Pointer) int { return 0 }
func (f *fakeUSearchAPI) saveBuffer(unsafe.Pointer, []byte) int32 {
	return 0
}

func (f *fakeUSearchAPI) reserve(_ unsafe.Pointer, capacity int) int32 {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reserveCapacity = append(f.reserveCapacity, capacity)
	return 0
}

func (f *fakeUSearchAPI) add(unsafe.Pointer, uint64, []float32) int32 {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.singleAddCalls++
	return -1
}

func (f *fakeUSearchAPI) addBatch(handle unsafe.Pointer, keys []uint64,
	vectors []float32, dimensions int) int32 {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.addBatchKeys = append(f.addBatchKeys, append([]uint64(nil), keys...))
	if f.addErr {
		return -1
	}
	native := (*fakeUSearchHandle)(handle)
	for i, key := range keys {
		start := i * dimensions
		native.vectors[key] = append([]float32(nil), vectors[start:start+dimensions]...)
	}
	return 0
}

func (f *fakeUSearchAPI) get(handle unsafe.Pointer, key uint64, vector []float32) int32 {
	f.calls.Add(1)
	values, ok := (*fakeUSearchHandle)(handle).vectors[key]
	if !ok || len(values) != len(vector) {
		return -1
	}
	copy(vector, values)
	return 0
}

func (f *fakeUSearchAPI) remove(unsafe.Pointer, uint64) int32 {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.singleRemoveCalls++
	return -1
}

func (f *fakeUSearchAPI) removeBatch(handle unsafe.Pointer, keys []uint64) int32 {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removeBatchKeys = append(f.removeBatchKeys, append([]uint64(nil), keys...))
	native := (*fakeUSearchHandle)(handle)
	for _, key := range keys {
		delete(native.vectors, key)
	}
	return 0
}

func (f *fakeUSearchAPI) compact(unsafe.Pointer) int32 {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.compactCalls++
	if f.compactErr {
		return -1
	}
	return 0
}

func (f *fakeUSearchAPI) save(handle unsafe.Pointer, path string) int32 {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.saveCalls++
	native := (*fakeUSearchHandle)(handle)
	data, err := json.Marshal(fakeUSearchDiskIndex{Dimensions: native.dimensions, Metric: native.metric, Vectors: native.vectors})
	if err != nil || f.saveErr == f.saveCalls {
		return -1
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return -1
	}
	return 0
}

func (f *fakeUSearchAPI) search(handle unsafe.Pointer, query []float32, count int, keys []uint64,
	distances []float32) (int32, int) {
	return f.searchMatching(handle, query, count, keys, distances, func(uint64) bool { return true })
}

func (f *fakeUSearchAPI) searchFiltered(handle unsafe.Pointer, query []float32, count int,
	allowed, keys []uint64, distances []float32) (int32, int) {
	return f.searchMatching(handle, query, count, keys, distances, func(key uint64) bool {
		_, ok := slices.BinarySearch(allowed, key)
		return ok
	})
}

func (f *fakeUSearchAPI) searchExcluded(handle unsafe.Pointer, query []float32, count int,
	excluded, keys []uint64, distances []float32) (int32, int) {
	return f.searchMatching(handle, query, count, keys, distances, func(key uint64) bool {
		_, ok := slices.BinarySearch(excluded, key)
		return !ok
	})
}

func (f *fakeUSearchAPI) searchMatching(handle unsafe.Pointer, query []float32, count int, keys []uint64,
	distances []float32, include func(uint64) bool) (int32, int) {
	f.calls.Add(1)
	native := (*fakeUSearchHandle)(handle)
	type match struct {
		key      uint64
		distance float32
	}
	var results []match
	for key, vector := range native.vectors {
		if !include(key) {
			continue
		}
		results = append(results, match{key: key, distance: fakeUSearchDistance(native.metric, query, vector)})
	}
	slices.SortFunc(results, func(left, right match) int {
		if order := cmp.Compare(left.distance, right.distance); order != 0 {
			return order
		}
		return cmp.Compare(left.key, right.key)
	})
	count = min(count, len(results))
	for idx, item := range results[:count] {
		keys[idx], distances[idx] = item.key, item.distance
	}
	return 0, count
}

func fakeUSearchDistance(metric uint32, query, vector []float32) float32 {
	var dot, normQuery, normVector, squared float64
	for idx, value := range query {
		left, right := float64(value), float64(vector[idx])
		delta := left - right
		dot += left * right
		normQuery += left * left
		normVector += right * right
		squared += delta * delta
	}
	switch metric {
	case usearchMetric(VectorCosine):
		return float32(1 - dot/math.Sqrt(normQuery*normVector))
	case usearchMetric(VectorDot):
		return float32(1 - dot)
	default:
		return float32(squared)
	}
}

func (f *fakeUSearchAPI) errorMessage(unsafe.Pointer) string { return "fake native failure" }

func TestUSearchQuantizationOptions(t *testing.T) {
	for _, test := range []struct {
		input, want VectorQuantization
		code        uint32
	}{
		{"", VectorQuantizationF32, 1},
		{VectorQuantizationF32, VectorQuantizationF32, 1},
		{VectorQuantizationF16, VectorQuantizationF16, 2},
		{VectorQuantizationBF16, VectorQuantizationBF16, 3},
		{VectorQuantizationI8, VectorQuantizationI8, 4},
	} {
		options, err := (USearchVectorOptions{Quantization: test.input}).normalized()
		if err != nil || options.Quantization != test.want || usearchQuantization(options.Quantization) != test.code {
			t.Errorf("quantization %q: got %q (%v), want %q (code %d)", test.input, options.Quantization, err, test.want, test.code)
		}
	}
	if _, err := (USearchVectorOptions{Quantization: "int4"}).normalized(); err == nil {
		t.Fatal("invalid quantization accepted")
	}
}

func TestUSearchVectorIndexBatchesAndCoalescesMutations(t *testing.T) {
	api := &fakeUSearchAPI{}
	vectorIndex := &usearchVectorIndex{
		api:      api,
		root:     t.TempDir(),
		options:  defaultUSearchVectorOptions(),
		manifest: newUsearchManifest(),
		reverse:  make(map[uint64]Identifier),
		indices:  make(map[string]unsafe.Pointer),
	}
	defer vectorIndex.Close()
	commit := func() error { return nil }

	err := vectorIndex.applyVectorBatch([]VectorChange{
		{ID: "one", Field: "embedding", Vector: []float32{1, 0}, Similarity: VectorCosine},
		{ID: "two", Field: "embedding", Vector: []float32{0, 1}, Similarity: VectorCosine},
		{ID: "one", Field: "embedding", Vector: []float32{0.25, 0.75}, Similarity: VectorCosine},
		{ID: "two", Delete: true},
	}, commit)
	if err != nil {
		t.Fatal(err)
	}
	if api.singleAddCalls != 0 || api.singleRemoveCalls != 0 {
		t.Fatalf("used scalar native mutations: add=%d remove=%d",
			api.singleAddCalls, api.singleRemoveCalls)
	}
	if len(api.removeBatchKeys) != 0 {
		t.Fatalf("unexpected removal batches: %v", api.removeBatchKeys)
	}
	if !reflect.DeepEqual(api.addBatchKeys, [][]uint64{{1}}) {
		t.Fatalf("unexpected addition batches: %v", api.addBatchKeys)
	}
	if !reflect.DeepEqual(api.reserveCapacity, []int{1}) {
		t.Fatalf("unexpected reserve calls: %v", api.reserveCapacity)
	}
	if api.compactCalls != 0 || api.saveCalls != 1 {
		t.Fatalf("compact/save calls were %d/%d, expected 0/1",
			api.compactCalls, api.saveCalls)
	}
	handle := (*fakeUSearchHandle)(vectorIndex.indices["embedding"])
	if !reflect.DeepEqual(handle.vectors, map[uint64][]float32{1: {0.25, 0.75}}) {
		t.Fatalf("unexpected final native vectors: %v", handle.vectors)
	}
	if err := vectorIndex.applyVectorBatch([]VectorChange{
		{ID: "three", Field: "embedding", Vector: []float32{1, 0}, Similarity: VectorCosine},
		{ID: "three", Field: "embedding", Vector: []float32{0, 1}, Similarity: VectorCosine},
		{ID: "four", Field: "embedding", Vector: []float32{1, 0}, Similarity: VectorCosine},
		{ID: "four", Delete: true},
	}, commit); err != nil {
		t.Fatal(err)
	}
	if len(api.removeBatchKeys) != 0 || api.compactCalls != 0 {
		t.Fatalf("new key caused removals %v and %d compactions", api.removeBatchKeys, api.compactCalls)
	}
	if err := vectorIndex.applyVectorBatch([]VectorChange{{ID: "one", Delete: true}}, commit); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(api.removeBatchKeys, [][]uint64{{1}}) || api.compactCalls != 1 {
		t.Fatalf("existing key removal batches %v, compactions %d", api.removeBatchKeys, api.compactCalls)
	}
}

func TestUSearchBatchAdderBoundsRowsPerCall(t *testing.T) {
	api := &fakeUSearchAPI{}
	handle := api.create(1, 0, usearchQuantization(VectorQuantizationF32), 0, 0, 0)
	adder := newUSearchBatchAdder(api, handle, 1)
	for key := uint64(1); key <= usearchBatchMaxRows+1; key++ {
		if err := adder.Add(key, []float32{float32(key)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := adder.Flush(); err != nil {
		t.Fatal(err)
	}
	if len(api.addBatchKeys) != 2 {
		t.Fatalf("got %d addition batches, expected 2", len(api.addBatchKeys))
	}
	if got := []int{len(api.addBatchKeys[0]), len(api.addBatchKeys[1])}; !reflect.DeepEqual(got, []int{usearchBatchMaxRows, 1}) {
		t.Fatalf("unexpected batch row counts: %v", got)
	}
}

type closeOrderDirectory struct {
	index.Directory
	onSegmentClose func()
}

func (d closeOrderDirectory) Load(kind string, id uint64) (*segment.Data, io.Closer, error) {
	data, closer, err := d.Directory.Load(kind, id)
	if err != nil || kind != index.ItemKindSegment {
		return data, closer, err
	}
	return data, closeOrderCloser{closer: closer, onClose: d.onSegmentClose}, nil
}

type closeOrderCloser struct {
	closer  io.Closer
	onClose func()
}

func (c closeOrderCloser) Close() error {
	c.onClose()
	if c.closer != nil {
		return c.closer.Close()
	}
	return nil
}

type closeOrderVectorIndex struct {
	onClose func()
}

func (v closeOrderVectorIndex) Search(string, []float32, int, Query) ([]VectorHit, error) {
	return nil, nil
}

func (v closeOrderVectorIndex) Close() error {
	v.onClose()
	return nil
}

func TestReaderCloseClosesVectorBeforeSnapshot(t *testing.T) {
	dir := t.TempDir()
	writer, err := OpenWriter(DefaultConfig(dir))
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Insert(NewDocument("doc-1").AddField(NewTextField("body", "alpha"))); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	var order []string
	cfg := DefaultConfig(dir)
	cfg.indexConfig.DirectoryFunc = func() index.Directory {
		return closeOrderDirectory{
			Directory:      index.NewFileSystemDirectory(dir),
			onSegmentClose: func() { order = append(order, "snapshot") },
		}
	}
	reader, err := OpenReader(cfg)
	if err != nil {
		t.Fatal(err)
	}
	reader.vector = closeOrderVectorIndex{onClose: func() { order = append(order, "vector") }}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(order, []string{"vector", "snapshot"}) {
		t.Fatalf("unexpected close order: %v", order)
	}
}

func TestEmbeddedVectorBoundsChecks(t *testing.T) {
	backend := NewEmbeddedUSearchVectorBackend()
	if payload, err := backend.BuildVectorPayload("vec", nil); err != nil || len(payload.DocIDs) != 0 {
		t.Fatalf("empty build: payload=%+v err=%v", payload, err)
	}
	if payload, err := backend.MergeVectorPayload("vec", nil); err != nil || len(payload.DocIDs) != 0 {
		t.Fatalf("empty merge: payload=%+v err=%v", payload, err)
	}
	_, err := backend.MergeVectorPayload("vec", []segment.VectorMergeInput{{
		Payload: segment.VectorPayload{
			Dimensions: 2,
			Similarity: string(VectorCosine),
			DocIDs:     []uint32{2},
		},
		NewDocNums: []uint64{0, 1},
	}})
	if err == nil {
		t.Fatal("accepted out-of-bounds embedded vector docID during merge")
	}

	cases := []struct {
		name     string
		key      uint64
		docIDs   []uint32
		docCount uint64
	}{
		{name: "zero key", key: 0, docIDs: []uint32{0}, docCount: 1},
		{name: "key out of bounds", key: 2, docIDs: []uint32{0}, docCount: 1},
		{name: "docID out of bounds", key: 1, docIDs: []uint32{2}, docCount: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := &fakeUSearchAPI{}
			handle := api.create(2, usearchMetric(VectorCosine), usearchQuantization(VectorQuantizationF32), 16, 128, 64)
			(*fakeUSearchHandle)(handle).vectors[tc.key] = []float32{1, 0}
			idx := &embeddedUSearchVectorIndex{
				fields: map[string][]embeddedUSearchSegment{
					"vec": {{
						api:           api,
						handle:        handle,
						payload:       segment.VectorPayload{Dimensions: 2, Similarity: string(VectorCosine), DocIDs: tc.docIDs},
						documentCount: tc.docCount,
					}},
				},
			}
			defer func() { _ = idx.Close() }()
			if _, err := idx.Search("vec", []float32{1, 0}, 1, nil); err == nil {
				t.Fatalf("accepted corrupt embedded vector case %q", tc.name)
			}
		})
	}
}

var _ usearchNativeAPI = (*fakeUSearchAPI)(nil)
