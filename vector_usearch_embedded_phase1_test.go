package bluge

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/fy0/bluge/index"
	"github.com/fy0/bluge/index/mergeplan"
	"github.com/fy0/bluge/segment"
)

const phase1VectorField = "embedding"

func TestEmbeddedPhase1FlatMetricsAndFilters(t *testing.T) {
	t.Setenv("BLUGE_USEARCH_LIBRARY_PATH", "")
	for _, similarity := range []VectorSimilarity{VectorCosine, VectorDot, VectorL2} {
		t.Run(string(similarity), func(t *testing.T) { phase1TestFlatMetric(t, similarity) })
	}
}

func phase1TestFlatMetric(t *testing.T, similarity VectorSimilarity) {
	t.Helper()
	backend := NewEmbeddedUSearchVectorBackend()
	config := phase1Config(t, backend.WithFlatThreshold(DefaultEmbeddedFlatThreshold))
	ids := []Identifier{"z", "a", "deleted", "middle"}
	vectors := [][]float32{{0.5, 1}, {0.5, 1}, {1, 0}, {0.25, 0}}
	docs := make([]*Document, len(ids))
	for pos, id := range ids {
		docs[pos] = NewDocument(string(id)).AddField(NewVectorFieldWithSimilarity(phase1VectorField, vectors[pos], similarity))
	}
	phase1Write(t, config, [][]*Document{docs}, ids[2])
	reader := phase1Open(t, backend, config)
	seg := reader.fields[phase1VectorField][0]
	if seg.payload.Backend != embeddedFlatBackendName || seg.handle != nil || seg.api != nil || seg.docOrder != nil {
		t.Fatalf("expected sorted Flat payload without native API: %+v", seg)
	}
	query := []float32{1, 0}
	hits := make([]VectorHit, 0, 3)
	for _, pos := range []int{0, 1, 3} {
		hits = append(hits, phase1Hit(ids[pos], uint64(pos), vectorScore(similarity, query, vectors[pos])))
	}
	slices.SortFunc(hits, func(first, second VectorHit) int {
		if betterFlatVectorHit(first, second) {
			return -1
		}
		if betterFlatVectorHit(second, first) {
			return 1
		}
		return 0
	})
	phase1AssertSearch(t, reader, query, 3, nil, nil, hits)
	phase1AssertSearch(t, reader, query, 1, nil, nil, hits[:1])
	want := []VectorHit{phase1Hit(ids[0], 0, vectorScore(similarity, query, vectors[0]))}
	phase1AssertSearch(t, reader, query, 3, []uint64{0, 2}, nil, want)
	phase1AssertSearch(t, reader, query, 3, nil, map[Identifier]struct{}{ids[0]: {}, ids[2]: {}}, want)
	phase1AssertSearch(t, reader, query, 0, nil, nil, nil)
}

func TestEmbeddedPhase1FlatValidation(t *testing.T) {
	backend := NewEmbeddedUSearchVectorBackend().WithFlatThreshold(4)
	negative := backend.WithFlatThreshold(-1)
	_, err := negative.BuildVectorPayload(phase1VectorField, nil)
	phase1AssertError(t, err, "flat threshold")
	_, err = negative.MergeVectorPayload(phase1VectorField, nil)
	phase1AssertError(t, err, "flat threshold")
	for _, values := range [][]float32{nil, {1}} {
		records := phase1Records(0, 2, 2)
		records[1].Values = values
		_, err := backend.BuildVectorPayload(phase1VectorField, records)
		if !errors.Is(err, ErrVectorInvalidDimension) {
			t.Fatalf("expected dimension error, got %v", err)
		}
	}
	records := phase1Records(0, 2, 2)
	records[0].Similarity = "invalid"
	_, err = backend.BuildVectorPayload(phase1VectorField, records)
	phase1AssertError(t, err, "similarity")
	phase1MalformedPayloads(t, backend)
}

func phase1MalformedPayloads(t *testing.T, backend *EmbeddedUSearchVectorBackend) {
	t.Helper()
	valid := phase1Build(t, backend, 0, 2, 2)
	for _, size := range []int{len(valid.Data) - 1, len(valid.Data) + 1} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			payload := valid
			payload.Data = make([]byte, size)
			config := phase1WritePayloads(t, backend, []segment.VectorPayload{payload})
			_, err := backend.OpenSnapshot(phase1Snapshot(t, config))
			phase1AssertError(t, err, "flat payload length")
			_, err = backend.MergeVectorPayload(phase1VectorField, []segment.VectorMergeInput{phase1Input(payload, 0)})
			phase1AssertError(t, err, "flat payload length")
		})
	}
	payload := valid
	payload.Similarity = "invalid"
	config := phase1WritePayloads(t, backend, []segment.VectorPayload{payload})
	_, err := backend.OpenSnapshot(phase1Snapshot(t, config))
	phase1AssertError(t, err, "similarity")
}

func TestEmbeddedPhase1FlatMerge(t *testing.T) {
	backend := NewEmbeddedUSearchVectorBackend().WithFlatThreshold(5).
		WithLibraryPath(filepath.Join(t.TempDir(), "missing"))
	first := phase1Build(t, backend, 1, 2, 2)
	second := phase1Build(t, backend, 3, 2, 2)
	if !bytes.HasPrefix(first.Data, []byte{0, 0, 0x80, 0x3f, 0, 0, 0, 0}) {
		t.Fatalf("Flat row is not packed little-endian float32: %x", first.Data)
	}
	merged := phase1Merge(t, backend, phase1Input(first, 0, 0), phase1Input(second, 1))
	want := append(bytes.Clone(first.Data[8:]), second.Data...)
	if merged.Backend != embeddedFlatBackendName || !slices.Equal(merged.DocIDs, []uint32{0, 1, 2}) || !bytes.Equal(merged.Data, want) {
		t.Fatalf("unexpected merged Flat payload: %+v", merged)
	}
	dead := phase1Input(first, 0, 0, 1)
	dead.Payload.Backend = vectorBackendUSearchName
	if empty := phase1Merge(t, backend, dead); len(empty.DocIDs) != 0 || empty.Backend != "" {
		t.Fatalf("all-deleted merge returned %+v", empty)
	}
	phase1CheckMergeValidation(t, backend, first)
}

func phase1CheckMergeValidation(t *testing.T, backend *EmbeddedUSearchVectorBackend, payload segment.VectorPayload) {
	t.Helper()
	valid := phase1Input(payload, 0)
	invalid := valid
	invalid.Payload.Backend = "unknown"
	_, err := backend.MergeVectorPayload(phase1VectorField, []segment.VectorMergeInput{valid, invalid})
	phase1AssertError(t, err, "backend")
	invalid = valid
	invalid.Payload.Dimensions++
	_, err = backend.MergeVectorPayload(phase1VectorField, []segment.VectorMergeInput{valid, invalid})
	phase1AssertError(t, err, "inconsistent")
	invalid = valid
	invalid.Payload.Similarity = string(VectorDot)
	_, err = backend.MergeVectorPayload(phase1VectorField, []segment.VectorMergeInput{valid, invalid})
	phase1AssertError(t, err, "inconsistent")
	invalid = valid
	invalid.NewDocNums = nil
	_, err = backend.MergeVectorPayload(phase1VectorField, []segment.VectorMergeInput{valid, invalid})
	phase1AssertError(t, err, "out of bounds")
}

func TestEmbeddedPhase1RecommendedMergePlan(t *testing.T) {
	options := DefaultEmbeddedVectorMergePlanOptions()
	if err := mergeplan.ValidateMergePlannerOptions(&options); err != nil {
		t.Fatal(err)
	}
	if options.MaxSegmentsPerTier != 4 || options.SegmentsPerMergeTask != 4 ||
		options.MaxSegmentsPerTier < options.SegmentsPerMergeTask || options.MaxSegmentSize != 5000000 ||
		options.TierGrowth != 10 || options.FloorSegmentSize != DefaultEmbeddedFlatThreshold || options.ReclaimDeletesWeight != 2.5 {
		t.Fatalf("unexpected embedded merge preset: %+v", options)
	}
	defaults := mergeplan.DefaultMergePlanOptions
	budget := mergeplan.CalcBudget(27000, options.FloorSegmentSize, &options)
	defaultBudget := mergeplan.CalcBudget(27000, defaults.FloorSegmentSize, &defaults)
	if budget*3 >= defaultBudget*2 {
		t.Fatalf("embedded segment budget %d is not materially lower than default %d", budget, defaultBudget)
	}
}

func phase1Config(t *testing.T, backend VectorBackend) Config {
	t.Helper()
	options := mergeplan.DefaultMergePlanOptions
	options.CalcBudget = func(int64, int64, *mergeplan.Options) int { return math.MaxInt }
	return DefaultConfig(t.TempDir()).WithVectorBackend(backend).WithMergePlanOptions(options)
}

func phase1Write(t *testing.T, config Config, batches [][]*Document, deleted ...Identifier) {
	t.Helper()
	writer, err := OpenWriter(config)
	if err != nil {
		t.Fatal(err)
	}
	defer phase1Close(t, writer)
	for _, docs := range batches {
		if err := writer.InsertMany(docs); err != nil {
			t.Fatal(err)
		}
	}
	if len(deleted) > 0 {
		batch := NewBatch()
		for _, id := range deleted {
			batch.Delete(NewDocument(string(id)).ID())
		}
		if err := writer.Batch(batch); err != nil {
			t.Fatal(err)
		}
	}
}

type phase1PayloadBackend struct {
	*EmbeddedUSearchVectorBackend
	payloads []segment.VectorPayload
}

func (b *phase1PayloadBackend) BuildVectorPayload(_ string, records []segment.VectorRecord) (segment.VectorPayload, error) {
	payload := b.payloads[0]
	b.payloads = b.payloads[1:]
	if len(records) != len(payload.DocIDs) {
		return segment.VectorPayload{}, fmt.Errorf("fixture has %d records and %d vector keys", len(records), len(payload.DocIDs))
	}
	return payload, nil
}

func phase1WritePayloads(t *testing.T, backend *EmbeddedUSearchVectorBackend,
	payloads []segment.VectorPayload, deleted ...Identifier) Config {
	t.Helper()
	config := phase1Config(t, &phase1PayloadBackend{EmbeddedUSearchVectorBackend: backend, payloads: payloads})
	batches := make([][]*Document, 0, len(payloads))
	start := 0
	for _, payload := range payloads {
		docs := make([]*Document, len(payload.DocIDs))
		for pos := range docs {
			docs[pos] = NewDocument(string(phase1ID(start + pos))).AddField(
				NewVectorFieldWithSimilarity(phase1VectorField, phase1Vector(1, int(payload.Dimensions)), VectorL2))
		}
		batches = append(batches, docs)
		start += len(docs)
	}
	phase1Write(t, config, batches, deleted...)
	return config
}

func phase1Snapshot(t *testing.T, config Config) *index.Snapshot {
	t.Helper()
	snapshot, err := index.OpenReader(config.indexConfig)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { phase1Close(t, snapshot) })
	return snapshot
}

func phase1Open(t *testing.T, backend *EmbeddedUSearchVectorBackend, config Config) *embeddedUSearchVectorIndex {
	t.Helper()
	vector, err := backend.OpenSnapshot(phase1Snapshot(t, config))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { phase1Close(t, vector) })
	return vector.(*embeddedUSearchVectorIndex)
}

func phase1Close(t *testing.T, closer interface{ Close() error }) {
	t.Helper()
	if err := closer.Close(); err != nil {
		t.Error(err)
	}
}

func phase1ID(doc int) Identifier { return Identifier(fmt.Sprintf("p1-%04d", doc)) }

func phase1Vector(value, dimensions int) []float32 {
	vector := make([]float32, dimensions)
	vector[0] = float32(value)
	return vector
}

func phase1Records(start, count, dimensions int) []segment.VectorRecord {
	records := make([]segment.VectorRecord, count)
	for pos := range records {
		records[pos] = segment.VectorRecord{DocNum: uint32(pos), Similarity: string(VectorL2), Values: phase1Vector(start+pos, dimensions)}
	}
	return records
}

func phase1Build(t *testing.T, backend *EmbeddedUSearchVectorBackend, start, count, dimensions int) segment.VectorPayload {
	t.Helper()
	payload, err := backend.BuildVectorPayload(phase1VectorField, phase1Records(start, count, dimensions))
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func phase1Input(payload segment.VectorPayload, mapped int, deleted ...int) segment.VectorMergeInput {
	nums := make([]uint64, len(payload.DocIDs))
	for doc := range nums {
		if slices.Contains(deleted, doc) {
			nums[doc] = math.MaxUint64
		} else {
			nums[doc] = uint64(mapped)
			mapped++
		}
	}
	return segment.VectorMergeInput{Payload: payload, NewDocNums: nums}
}

func phase1Merge(t *testing.T, backend *EmbeddedUSearchVectorBackend, inputs ...segment.VectorMergeInput) segment.VectorPayload {
	t.Helper()
	payload, err := backend.MergeVectorPayload(phase1VectorField, inputs)
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func phase1Hit(id Identifier, doc uint64, score float64) VectorHit {
	return VectorHit{ID: id, Number: doc, HasNumber: true, Score: score}
}

func phase1NumberedHit(doc int, score float64) VectorHit {
	return phase1Hit(phase1ID(doc), uint64(doc), score)
}

func phase1AssertSearch(t *testing.T, reader *embeddedUSearchVectorIndex, query []float32, k int,
	allowedDocs []uint64, allowedIDs map[Identifier]struct{}, want []VectorHit) {
	t.Helper()
	hits, err := reader.searchCandidates(phase1VectorField, query, k, allowedIDs, allowedDocs)
	if err != nil || !slices.Equal(hits, want) {
		t.Fatalf("search with k=%d docs=%v ids=%v: got %v, want %v, error %v", k, allowedDocs, allowedIDs, hits, want, err)
	}
}

func phase1AssertError(t *testing.T, err error, message string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), message) {
		t.Fatalf("expected %q error, got %v", message, err)
	}
}

func TestEmbeddedPhase1MixedSegments(t *testing.T) {
	backend := NewEmbeddedUSearchVectorBackend().WithLibraryPath(embeddedTestLibrary(t)).WithFlatThreshold(5)
	first := phase1Build(t, backend, 0, 2, 4)
	second := phase1Build(t, backend, 2, 3, 4)
	promoted := phase1Merge(t, backend, phase1Input(first, 0), phase1Input(second, 2))
	phase1AssertHNSWVectors(t, backend, promoted, phase1Values(0, 5))
	native := phase1Build(t, backend, 2, 5, 4)
	if native.Backend != vectorBackendUSearchName {
		t.Fatalf("build at threshold selected %q", native.Backend)
	}
	phase1TestMixedSnapshot(t, backend, first, native)
	merged := phase1Merge(t, backend, phase1Input(first, 0), phase1Input(native, 2))
	phase1AssertHNSWVectors(t, backend, merged, phase1Values(0, 7))
	demoted := phase1Merge(t, backend.WithFlatThreshold(8), phase1Input(first, 0), phase1Input(native, 2, 0))
	want := []int{0, 1, 3, 4, 5, 6}
	if demoted.Backend != embeddedFlatBackendName || !bytes.HasPrefix(demoted.Data, first.Data) || len(demoted.DocIDs) != len(want) {
		t.Fatalf("unexpected demoted payload: %+v", demoted)
	}
	for pos, doc := range demoted.DocIDs {
		vector := make([]float32, demoted.Dimensions)
		decodeEmbeddedFlatRow(embeddedFlatRow(demoted, pos), vector)
		if doc != uint32(pos) || !slices.Equal(vector, phase1Vector(want[pos], len(vector))) {
			t.Fatalf("demoted row %d (doc %d): %v", pos, doc, vector)
		}
	}
}

func phase1TestMixedSnapshot(t *testing.T, backend *EmbeddedUSearchVectorBackend, flat, native segment.VectorPayload) {
	t.Helper()
	config := phase1WritePayloads(t, backend, []segment.VectorPayload{flat, native}, phase1ID(2))
	missing := backend.WithLibraryPath(filepath.Join(t.TempDir(), "missing"))
	if _, err := missing.OpenSnapshot(phase1Snapshot(t, config)); !errors.Is(err, ErrVectorUnsupported) {
		t.Fatalf("mixed snapshot without native library: %v", err)
	}
	reader := phase1Open(t, backend.WithFlatThreshold(-1), config)
	query := phase1Vector(2, int(flat.Dimensions))
	phase1AssertSearch(t, reader, query, 2, nil, nil, []VectorHit{phase1NumberedHit(1, -1), phase1NumberedHit(3, -1)})
	phase1AssertSearch(t, reader, query, 2, []uint64{0, 2, 4}, nil,
		[]VectorHit{phase1NumberedHit(0, -4), phase1NumberedHit(4, -4)})
	phase1AssertSearch(t, reader, query, 2, nil, map[Identifier]struct{}{phase1ID(1): {}, phase1ID(2): {}, phase1ID(5): {}},
		[]VectorHit{phase1NumberedHit(1, -1), phase1NumberedHit(5, -9)})
}

func TestEmbeddedB1RejectsNonCosine(t *testing.T) {
	backend := NewEmbeddedUSearchVectorBackend().WithOptions(USearchVectorOptions{Quantization: VectorQuantizationB1}).
		WithLibraryPath(filepath.Join(t.TempDir(), "missing"))
	for _, similarity := range []VectorSimilarity{VectorL2, VectorDot} {
		t.Run(string(similarity), func(t *testing.T) {
			records := []segment.VectorRecord{{Similarity: string(similarity), Values: []float32{1, -1}}}
			want := fmt.Sprintf("usearch quantization %q does not support similarity %q", VectorQuantizationB1, similarity)
			if _, err := backend.BuildVectorPayload(phase1VectorField, records); err == nil || err.Error() != want {
				t.Fatalf("build error = %v, want %q", err, want)
			}
			flat, err := backend.WithFlatThreshold(2).BuildVectorPayload(phase1VectorField, records)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = backend.MergeVectorPayload(phase1VectorField, []segment.VectorMergeInput{phase1Input(flat, 0)}); err == nil || err.Error() != want {
				t.Fatalf("merge error = %v, want %q", err, want)
			}
		})
	}
}

func TestEmbeddedPhase1SerializedOptions(t *testing.T) {
	backend := NewEmbeddedUSearchVectorBackend().WithLibraryPath(embeddedTestLibrary(t))
	payload := phase1Build(t, backend, 1, 12, 8)
	options := defaultUSearchVectorOptions()
	if !usearchPayloadMatchesOptions(payload.Data, 8, VectorL2, options) {
		t.Fatal("serialized F32 options did not match")
	}
	for _, quant := range []VectorQuantization{VectorQuantizationBF16, VectorQuantizationF16, VectorQuantizationI8, VectorQuantizationE5M2} {
		changed := options
		changed.Quantization = quant
		if usearchPayloadMatchesOptions(payload.Data, 8, VectorL2, changed) {
			t.Fatalf("F32 index matched %s", quant)
		}
		quantized := phase1Build(t, backend.WithOptions(changed), 1, 12, 8)
		if !usearchPayloadMatchesOptions(quantized.Data, 8, VectorL2, changed) {
			t.Fatalf("serialized %s options did not match", quant)
		}
	}
	changed := options
	changed.Connectivity++
	if usearchPayloadMatchesOptions(payload.Data, 8, VectorL2, changed) ||
		usearchPayloadMatchesOptions(payload.Data, 8, VectorDot, options) ||
		usearchPayloadMatchesOptions(payload.Data, 9, VectorL2, options) ||
		usearchPayloadMatchesOptions(payload.Data[:104], 8, VectorL2, options) {
		t.Fatal("reused index with different connectivity, metric, dimensions, or truncated header")
	}
	bad := bytes.Clone(payload.Data)
	copy(bad, bytes.Repeat([]byte{0xff}, 8))
	if usearchPayloadMatchesOptions(bad, 8, VectorL2, options) {
		t.Fatal("reused index with overflowing matrix offset")
	}
}

const (
	phase1BaseCount  = 340
	phase1Dimensions = 64
)

func TestEmbeddedPhase1IncrementalMerge(t *testing.T) {
	backend := NewEmbeddedUSearchVectorBackend().WithLibraryPath(embeddedTestLibrary(t)).WithFlatThreshold(16)
	base := phase1Build(t, backend, 0, phase1BaseCount, phase1Dimensions)
	flat := phase1Build(t, backend, phase1BaseCount, 8, phase1Dimensions)
	t.Run("append", func(t *testing.T) { phase1TestAppend(t, backend, base, flat) })
	t.Run("holes", func(t *testing.T) { phase1TestHoles(t, backend, base, flat) })
	t.Run("overflow", func(t *testing.T) { phase1TestOverflow(t, backend, base, flat) })
	t.Run("rebuild", func(t *testing.T) { phase1TestRebuild(t, backend, base) })
	t.Run("passthrough", func(t *testing.T) { phase1TestPassthrough(t, backend, base) })
}

func phase1TestAppend(t *testing.T, backend *EmbeddedUSearchVectorBackend, base, flat segment.VectorPayload) {
	t.Helper()
	flatCount := len(flat.DocIDs)
	native := phase1Build(t, backend, phase1BaseCount+flatCount, 16, phase1Dimensions)
	merged := phase1Merge(t, backend, phase1Input(flat, 0), phase1Input(base, flatCount),
		phase1Input(native, phase1BaseCount+flatCount))
	for pos, doc := range merged.DocIDs[:phase1BaseCount] {
		if doc != uint32(pos+flatCount) {
			t.Fatalf("pure append did not retain base key %d: doc %d", pos+1, doc)
		}
	}
	want := append(phase1Values(phase1BaseCount, flatCount), phase1Values(0, phase1BaseCount)...)
	want = append(want, phase1Values(phase1BaseCount+flatCount, len(native.DocIDs))...)
	phase1AssertHNSWVectors(t, backend, merged, want)
}

func phase1TestHoles(t *testing.T, backend *EmbeddedUSearchVectorBackend, base, flat segment.VectorPayload) {
	t.Helper()
	removed := []int{0, 7, 16, 39}
	baseLive := phase1BaseCount - len(removed)
	merged := phase1Merge(t, backend, phase1Input(base, 0, removed...), phase1Input(flat, baseLive))
	for idx, pos := range removed {
		if merged.DocIDs[pos] != uint32(baseLive+idx) {
			t.Fatalf("hole at key %d was not refilled in order", pos+1)
		}
	}
	if merged.DocIDs[1] != 0 {
		t.Fatal("surviving base key moved")
	}
	phase1AssertHNSWVectors(t, backend, merged, phase1RemainingValues(removed, len(flat.DocIDs)))
}

func phase1TestOverflow(t *testing.T, backend *EmbeddedUSearchVectorBackend, base, flat segment.VectorPayload) {
	t.Helper()
	removed := phase1Values(0, 11)
	baseLive := phase1BaseCount - len(removed)
	merged := phase1Merge(t, backend, phase1Input(base, 0, removed...), phase1Input(flat, baseLive))
	if !slices.Equal(merged.DocIDs[:3], []uint32{326, 327, 328}) || slices.IsSorted(merged.DocIDs) {
		t.Fatalf("expected overflow rows in the first holes: %v", merged.DocIDs[:11])
	}
	phase1AssertHNSWVectors(t, backend, merged, phase1RemainingValues(removed, len(flat.DocIDs)))
	phase1TestOverflowSnapshot(t, backend, merged)
}

func phase1TestOverflowSnapshot(t *testing.T, backend *EmbeddedUSearchVectorBackend, merged segment.VectorPayload) {
	t.Helper()
	payloads := []segment.VectorPayload{merged}
	query := phase1Vector(337, phase1Dimensions)
	reader := phase1Open(t, backend, phase1WritePayloads(t, backend, payloads))
	if reader.fields[phase1VectorField][0].docOrder == nil {
		t.Fatal("unordered segment did not build an inverse mapping")
	}
	phase1AssertSearch(t, reader, query, 1, nil, nil, []VectorHit{phase1NumberedHit(326, 0)})
	reader = phase1Open(t, backend, phase1WritePayloads(t, backend, payloads, phase1ID(0), phase1ID(326)))
	seg := reader.fields[phase1VectorField][0]
	if keys := seg.deletedKeys(); !slices.Equal(keys, []uint64{1, 12}) {
		t.Fatalf("deleted keys are not in key order: %v", keys)
	}
	allowedDocs := []uint64{0, 325, 326, 327}
	keys, _ := seg.allowedKeys(allowedDocs)
	if !slices.Equal(keys, []uint64{2, 337}) {
		t.Fatalf("allowed keys are not in key order: %v", keys)
	}
	want := []VectorHit{phase1NumberedHit(325, -1), phase1NumberedHit(327, -1)}
	phase1AssertSearch(t, reader, query, 2, nil, nil, want)
	phase1AssertSearch(t, reader, query, 2, allowedDocs, nil, want)
	allowedIDs := map[Identifier]struct{}{phase1ID(0): {}, phase1ID(325): {}, phase1ID(326): {}, phase1ID(327): {}}
	phase1AssertSearch(t, reader, query, 2, nil, allowedIDs, want)
}

func phase1TestRebuild(t *testing.T, backend *EmbeddedUSearchVectorBackend, base segment.VectorPayload) {
	t.Helper()
	removed := phase1Values(0, phase1BaseCount/5+1)
	rebuilt := phase1Merge(t, backend, phase1Input(base, 0, removed...))
	if !slices.IsSorted(rebuilt.DocIDs) {
		t.Fatal("merge with >20% deletes did not rebuild with new keys")
	}
	phase1AssertHNSWVectors(t, backend, rebuilt, phase1RemainingValues(removed, 0))
	options := defaultUSearchVectorOptions()
	options.Quantization = VectorQuantizationBF16
	quantized := phase1Merge(t, backend.WithOptions(options), phase1Input(base, 0))
	if len(quantized.Data) >= len(base.Data) || !usearchPayloadMatchesOptions(quantized.Data, phase1Dimensions, VectorL2, options) {
		t.Fatalf("quantization rebuild: F32 %d bytes, BF16 %d bytes", len(base.Data), len(quantized.Data))
	}
}

func phase1TestPassthrough(t *testing.T, backend *EmbeddedUSearchVectorBackend, base segment.VectorPayload) {
	t.Helper()
	input := phase1Input(base, 0)
	slices.Reverse(input.NewDocNums)
	missing := backend.WithLibraryPath(filepath.Join(t.TempDir(), "missing"))
	merged := phase1Merge(t, missing, input)
	if !bytes.Equal(merged.Data, base.Data) || &merged.Data[0] == &base.Data[0] {
		t.Fatal("no-delete passthrough did not clone the original graph bytes")
	}
	for pos, doc := range merged.DocIDs {
		if doc != uint32(input.NewDocNums[pos]) {
			t.Fatalf("passthrough key %d mapped to doc %d, want %d", pos+1, doc, input.NewDocNums[pos])
		}
	}
}

func phase1Values(start, count int) []int {
	values := make([]int, count)
	for pos := range values {
		values[pos] = start + pos
	}
	return values
}

func phase1RemainingValues(removed []int, added int) []int {
	values := phase1Values(0, phase1BaseCount+added)
	return slices.DeleteFunc(values, func(value int) bool { return slices.Contains(removed, value) })
}

func phase1AssertHNSWVectors(t *testing.T, backend *EmbeddedUSearchVectorBackend, payload segment.VectorPayload, want []int) {
	t.Helper()
	if payload.Backend != vectorBackendUSearchName || len(payload.DocIDs) != len(want) {
		t.Fatalf("expected %d HNSW rows, got %s/%d", len(want), payload.Backend, len(payload.DocIDs))
	}
	api, err := loadUSearchAPI(backend.libraryPath)
	if err != nil {
		t.Fatal(err)
	}
	handle := api.viewBuffer(payload.Data)
	if handle == nil {
		t.Fatal("cannot view merged HNSW payload")
	}
	defer func() {
		api.destroy(handle)
		runtime.KeepAlive(payload.Data)
	}()
	if api.size(handle) != len(want) || api.dimensions(handle) != int(payload.Dimensions) {
		t.Fatal("native index shape does not match payload")
	}
	vector := make([]float32, payload.Dimensions)
	for pos, doc := range payload.DocIDs {
		if err := getEmbeddedMergeVector(api, handle, uint64(pos+1), vector); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(vector, phase1Vector(want[doc], len(vector))) {
			t.Fatalf("key %d mapped to doc %d with unexpected vector %v", pos+1, doc, vector)
		}
	}
}

type phase1SearchCase struct {
	query []float32
	docs  []uint64
	ids   map[Identifier]struct{}
	want  []VectorHit
}

func TestEmbeddedPhase1ConcurrentSearch(t *testing.T) {
	backend := NewEmbeddedUSearchVectorBackend().WithLibraryPath(embeddedTestLibrary(t)).WithFlatThreshold(5)
	flat := phase1Build(t, backend, -4, 4, 8)
	unordered := phase1Build(t, backend, 0, 24, 8)
	slices.Reverse(unordered.DocIDs)
	native := phase1Build(t, backend, 24, 16, 8)
	payloads := []segment.VectorPayload{flat, unordered, native}
	config := phase1WritePayloads(t, backend, payloads, phase1ID(27), phase1ID(28))
	reader := phase1Open(t, backend, config)
	segments := reader.fields[phase1VectorField]
	if len(segments) != 3 || segments[1].docOrder == nil {
		t.Fatal("expected a mixed, three-segment snapshot with an unordered HNSW segment")
	}
	cases := phase1ConcurrentCases()
	previous := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(previous)
	for _, test := range cases {
		phase1AssertSearch(t, reader, test.query, 3, test.docs, test.ids, test.want)
	}
	runtime.GOMAXPROCS(max(2, previous))
	phase1RunConcurrentSearches(t, reader, cases)
}

func phase1ConcurrentCases() []phase1SearchCase {
	query := phase1Vector(23, 8)
	return []phase1SearchCase{
		{query: phase1Vector(0, 8), want: []VectorHit{phase1NumberedHit(3, -1), phase1NumberedHit(26, -1), phase1NumberedHit(2, -4)}},
		{
			query: query, docs: []uint64{2, 4, 26, 27, 28, 29},
			want: []VectorHit{phase1NumberedHit(4, 0), phase1NumberedHit(29, -4), phase1NumberedHit(26, -484)},
		},
		{
			query: query, ids: map[Identifier]struct{}{phase1ID(2): {}, phase1ID(4): {}, phase1ID(27): {}, phase1ID(28): {}, phase1ID(29): {}},
			want: []VectorHit{phase1NumberedHit(4, 0), phase1NumberedHit(29, -4), phase1NumberedHit(2, -625)},
		},
	}
}

func phase1RunConcurrentSearches(t *testing.T, reader *embeddedUSearchVectorIndex, cases []phase1SearchCase) {
	t.Helper()
	var wg sync.WaitGroup
	const callers = 8
	wg.Add(callers)
	for range callers {
		go func() {
			defer wg.Done()
			for range 10 {
				for _, test := range cases {
					hits, err := reader.searchCandidates(phase1VectorField, test.query, 3, test.ids, test.docs)
					if err != nil || !slices.Equal(hits, test.want) {
						t.Errorf("concurrent search: got %v, want %v, error %v", hits, test.want, err)
						return
					}
				}
			}
		}()
	}
	wg.Wait()
}

func TestEmbeddedSearchAllowedKeysInversion(t *testing.T) {
	if got := complementSegmentKeys(4, []uint64{1, 2, 3, 4}); len(got) != 0 {
		t.Fatalf("full complement = %v, want empty", got)
	}
	if got := complementSegmentKeys(5, []uint64{2, 2, 4}); !slices.Equal(got, []uint64{1, 3, 5}) {
		t.Fatalf("sparse complement = %v, want [1 3 5]", got)
	}
	if got := complementSegmentKeys(3, nil); !slices.Equal(got, []uint64{1, 2, 3}) {
		t.Fatalf("empty complement = %v, want [1 2 3]", got)
	}

	backend := NewEmbeddedUSearchVectorBackend().WithLibraryPath(embeddedTestLibrary(t)).WithFlatThreshold(4)
	native := phase1Build(t, backend, 0, 16, 8)
	// Clean segment: 100% match -> unfiltered fast path; 75% match -> excluded blacklist.
	cleanCfg := phase1WritePayloads(t, backend, []segment.VectorPayload{native})
	cleanReader := phase1Open(t, backend, cleanCfg)
	allDocs := make([]uint64, 16)
	for i := range allDocs {
		allDocs[i] = uint64(i)
	}
	query := phase1Vector(15, 8)
	phase1AssertSearch(t, cleanReader, query, 3, allDocs, nil, []VectorHit{
		phase1NumberedHit(15, 0), phase1NumberedHit(14, -1), phase1NumberedHit(13, -4),
	})
	highSelectivity := make([]uint64, 0, 12)
	for i := uint64(0); i < 16; i++ {
		if i != 15 && i != 14 && i != 0 && i != 1 {
			highSelectivity = append(highSelectivity, i)
		}
	}
	phase1AssertSearch(t, cleanReader, query, 3, highSelectivity, nil, []VectorHit{
		phase1NumberedHit(13, -4), phase1NumberedHit(12, -9), phase1NumberedHit(11, -16),
	})

	// Segment with deletions: deleted doc 13 must stay excluded even under >50% filter inversion.
	delCfg := phase1WritePayloads(t, backend, []segment.VectorPayload{native}, phase1ID(13))
	delReader := phase1Open(t, backend, delCfg)
	phase1AssertSearch(t, delReader, query, 3, highSelectivity, nil, []VectorHit{
		phase1NumberedHit(12, -9), phase1NumberedHit(11, -16), phase1NumberedHit(10, -25),
	})
	// Passing all doc numbers when doc 13 is deleted must invert to excluding [14] (1-based key of doc 13).
	phase1AssertSearch(t, delReader, query, 3, allDocs, nil, []VectorHit{
		phase1NumberedHit(15, 0), phase1NumberedHit(14, -1), phase1NumberedHit(12, -9),
	})
}
