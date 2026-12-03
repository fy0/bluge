package bluge

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"path/filepath"
	"slices"
	"testing"

	"github.com/fy0/bluge/segment"
)

const flatSQ8TestDims = 1024

func TestFlatSQ8CodecAndScores(t *testing.T) {
	vector := []float32{1, -1, 0.5, -0.5, 0.2}
	query := []float32{0.5, -0.25, 0.5, 1, 0.3}
	row := make([]byte, flatSQ8RowStride(len(vector)))
	decoded := make([]float32, len(vector))
	encodeFlatSQ8Row(row, vector)
	if scale := math.Float32frombits(binary.LittleEndian.Uint32(row)); scale != float32(1.0/127.0) {
		t.Fatalf("scale = %g", scale)
	}
	for pos, want := range []int8{127, -127, 64, -64, 25} {
		if actual := int8(row[4+pos]); actual != want {
			t.Fatalf("quantized value %d = %d, want %d", pos, actual, want)
		}
	}
	decodeFlatSQ8Row(row, decoded)
	for pos, value := range decoded {
		if math.Abs(float64(value-vector[pos])) > 1.0/254.0+1e-7 {
			t.Fatalf("decoded value %d = %g, want %g", pos, value, vector[pos])
		}
	}
	norm := flatQueryNormSq(query)
	for _, similarity := range []VectorSimilarity{VectorL2, VectorDot, VectorCosine} {
		score := vectorScoreSQ8(similarity, query, norm, row)
		if want := vectorScore(similarity, query, decoded); math.Abs(score-want) > 1e-6 {
			t.Fatalf("%s direct score %g differs from decoded score %g", similarity, score, want)
		}
		if want := vectorScore(similarity, query, vector); math.Abs(score-want) > 0.02 {
			t.Fatalf("%s SQ8 score %g differs from original score %g", similarity, score, want)
		}
	}
	zero := make([]float32, len(vector))
	if score := vectorScoreSQ8(VectorCosine, zero, 0, row); score != 0 {
		t.Fatalf("cosine with zero query = %g", score)
	}
	encodeFlatSQ8Row(row, zero)
	decodeFlatSQ8Row(row, decoded)
	if !bytes.Equal(row, make([]byte, len(row))) || !slices.Equal(decoded, zero) {
		t.Fatalf("zero vector produced %v, decoded as %v", row, decoded)
	}
	for _, similarity := range []VectorSimilarity{VectorL2, VectorDot, VectorCosine} {
		if got, want := vectorScoreSQ8(similarity, query, norm, row), vectorScore(similarity, query, zero); got != want {
			t.Fatalf("%s score against zero = %g, want %g", similarity, got, want)
		}
	}
}

func TestCollectionFlatSQ8(t *testing.T) {
	for _, similarity := range []VectorSimilarity{VectorL2, VectorDot, VectorCosine} {
		t.Run(string(similarity), func(t *testing.T) { testCollectionFlatSQ8(t, similarity) })
	}
}

func testCollectionFlatSQ8(t *testing.T, similarity VectorSimilarity) {
	t.Helper()
	cfg := DefaultCollectionConfig(t.TempDir())
	cfg.LibraryPath = filepath.Join(cfg.Path, "missing-usearch")
	c := deltaOpenWriter(t, cfg)
	spec := VectorSpaceSpec{ID: deltaTestSpace, Dims: flatSQ8TestDims, Similarity: similarity,
		Storage: vectorBackendFlatName, Quantization: VectorQuantizationSQ8}
	deltaCheck(t, c.CreateVectorSpace(spec))
	_, err := c.UpsertDocuments([]*Document{collectionTestDoc("a", "keep"), collectionTestDoc("b", "drop"),
		collectionTestDoc("c", "keep")}, "1", "1", "1")
	deltaCheck(t, err)
	deltaCheck(t, c.UpsertVectors(spec.ID, []VectorRecord{
		{ID: "a", Revision: "1", Vector: phase1Vector(1, spec.Dims)},
		{ID: "b", Revision: "1", Vector: phase1Vector(2, spec.Dims)},
		{ID: "c", Revision: "1", Vector: phase1Vector(-1, spec.Dims)},
	}))
	deltaCheck(t, c.CompactVectors())
	ref := c.spaces[spec.ID].active().Parts[0]
	wantSize := int64(collectionFlatHeader + 3*flatSQ8RowStride(spec.Dims))
	f32Size := int64(collectionFlatHeader + 3*spec.Dims*embeddedFloat32Bytes)
	if ref.Format != vectorBackendFlatName || ref.VecSize != wantSize || ref.VecSize*100 > f32Size*26 || ref.RescoreSize != 0 {
		t.Fatalf("unexpected SQ8 flat part: %+v", ref)
	}
	reader := deltaRead(t, c)
	query := phase1Vector(1, spec.Dims)
	hits := sq8CollectionSearch(t, reader, query, 3, nil)
	if similarity == VectorDot {
		assertVectorIDs(t, hits, "b", "a", "c")
	} else {
		assertVectorIDs(t, hits, "a", "b", "c")
	}
	assertVectorIDs(t, sq8CollectionSearch(t, reader, query, 3, NewTermQuery("keep").SetField("body")), "a", "c")
	deltaCheck(t, reader.Close())
	deltaCheck(t, c.DeleteDocuments("b"))
	deltaCheck(t, c.CompactVectors())
	deltaCheck(t, c.Close())
	deltaCheck(t, VerifyCollection(context.Background(), cfg))
	reader, err = OpenCollectionReader(cfg, spec.ID)
	deltaCheck(t, err)
	defer phase1Close(t, reader)
	hits = sq8CollectionSearch(t, reader, query, 3, nil)
	assertVectorIDs(t, hits, "a", "c")
	wantFirst := vectorScore(similarity, query, query)
	wantSecond := vectorScore(similarity, query, phase1Vector(-1, spec.Dims))
	if math.Abs(hits[0].Score-wantFirst) > 1e-6 || math.Abs(hits[1].Score-wantSecond) > 1e-6 {
		t.Fatalf("unexpected scores after SQ8 compaction: %v", hits)
	}
}

func sq8CollectionSearch(t *testing.T, reader *CollectionReader, query []float32, k int, filter Query) []VectorHit {
	t.Helper()
	request := NewVectorSearchRequest(collectionVectorField, query).SetK(k).SetFilter(filter)
	hits, err := reader.SearchVectorRequest(context.Background(), deltaTestSpace, request)
	deltaCheck(t, err)
	return hits
}

func TestEmbeddedFlatSQ8WriteAndSearch(t *testing.T) {
	backend := NewEmbeddedUSearchVectorBackend().WithLibraryPath(filepath.Join(t.TempDir(), "missing-usearch"))
	sq8 := backend.WithOptions(USearchVectorOptions{Quantization: VectorQuantizationSQ8}).WithFlatThreshold(math.MaxInt)
	config := phase1Config(t, sq8)
	first, second := NewDocument("a"), NewDocument("b")
	query, other := []float32{127, 64}, []float32{64, -127}
	metrics := []VectorSimilarity{VectorL2, VectorDot, VectorCosine}
	for _, metric := range metrics {
		first.AddField(NewVectorFieldWithSimilarity(string(metric), query, metric))
		second.AddField(NewVectorFieldWithSimilarity(string(metric), other, metric))
	}
	phase1Write(t, config, [][]*Document{{first, second}})
	reader, err := OpenReader(config.WithVectorBackend(backend))
	deltaCheck(t, err)
	defer phase1Close(t, reader)
	for _, metric := range metrics {
		hits, err := reader.VectorSearch(context.Background(), string(metric), query, 2, nil)
		deltaCheck(t, err)
		assertVectorIDs(t, hits, "a", "b")
		if hits[0].Score != vectorScore(metric, query, query) || hits[1].Score != vectorScore(metric, query, other) {
			t.Fatalf("unexpected %s SQ8 scores: %v", metric, hits)
		}
	}
}

func TestEmbeddedFlatSQ8Merge(t *testing.T) {
	backend := NewEmbeddedUSearchVectorBackend().WithLibraryPath(filepath.Join(t.TempDir(), "missing-usearch"))
	sq8 := backend.WithOptions(USearchVectorOptions{Quantization: VectorQuantizationSQ8})
	if usearchQuantization(VectorQuantizationSQ8) != 0 {
		t.Fatal("SQ8 must not have a native quantization code")
	}
	_, err := sq8.options.normalized()
	phase1AssertError(t, err, "unsupported usearch quantization")
	_, err = sq8.WithFlatThreshold(10).BuildVectorPayload(phase1VectorField, phase1Records(1, 2, flatSQ8TestDims))
	phase1AssertError(t, err, "flat threshold math.MaxInt")
	_, err = sq8.MergeVectorPayload(phase1VectorField, nil)
	phase1AssertError(t, err, "flat threshold math.MaxInt")
	sq8 = sq8.WithFlatThreshold(math.MaxInt)
	f32 := backend.WithFlatThreshold(math.MaxInt)
	first := phase1Build(t, sq8, 1, 2, flatSQ8TestDims)
	second := phase1Build(t, f32, 3, 1, flatSQ8TestDims)
	if first.Backend != embeddedFlatSQ8BackendName || len(first.Data) != 2*flatSQ8RowStride(flatSQ8TestDims) ||
		len(first.Data)*100 > len(second.Data)*2*26 {
		t.Fatalf("unexpected SQ8 payload: backend %q, bytes %d", first.Backend, len(first.Data))
	}
	malformed := first
	malformed.Data = malformed.Data[:len(malformed.Data)-1]
	phase1AssertError(t, validateEmbeddedFlatPayload(malformed), "payload length")
	inputs := []segment.VectorMergeInput{phase1Input(first, 0, 1), phase1Input(second, 1)}
	merged := phase1Merge(t, sq8, inputs...)
	if merged.Backend != embeddedFlatSQ8BackendName || !slices.Equal(merged.DocIDs, []uint32{0, 1}) ||
		!bytes.Equal(embeddedFlatRow(merged, 0), embeddedFlatRow(first, 0)) {
		t.Fatal("SQ8 merge did not retain the surviving row verbatim")
	}
	converted := phase1Merge(t, f32, phase1Input(merged, 0))
	decoded := make([]float32, flatSQ8TestDims)
	decodeEmbeddedFlatRow(embeddedFlatRow(converted, 1), decoded)
	if converted.Backend != embeddedFlatBackendName || math.Abs(float64(decoded[0]-3)) > 1e-6 {
		t.Fatalf("SQ8 to F32 merge: backend %q, vector[0] = %g", converted.Backend, decoded[0])
	}
	config := phase1WritePayloads(t, sq8, []segment.VectorPayload{merged}).WithVectorBackend(backend)
	reader, err := OpenReader(config)
	deltaCheck(t, err)
	defer phase1Close(t, reader)
	query := phase1Vector(1, flatSQ8TestDims)
	hits, err := reader.VectorSearch(context.Background(), phase1VectorField, query, 2, nil)
	deltaCheck(t, err)
	assertVectorIDs(t, hits, phase1ID(0), phase1ID(1))
	filter := NewTermQuery(string(phase1ID(1))).SetField(_idField)
	hits, err = reader.VectorSearch(context.Background(), phase1VectorField, query, 2, filter)
	deltaCheck(t, err)
	assertVectorIDs(t, hits, phase1ID(1))
	if math.Abs(hits[0].Score+4) > 1e-6 {
		t.Fatalf("unexpected SQ8 merged score: %v", hits)
	}
}
