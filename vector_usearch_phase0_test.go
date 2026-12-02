//go:build (windows || linux || darwin) && (amd64 || arm64)

package bluge

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"unsafe"

	"github.com/RoaringBitmap/roaring/v2"

	"github.com/fy0/bluge/segment"
)

const (
	phase0Dimensions = 512
	phase0Group      = "group"
	phase0Selected   = "selected"
)

var phase0IDs = [...]Identifier{"alpha", "beta", "gamma"}

func phase0Check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func phase0Vector(position int) []float32 {
	values := make([]float32, phase0Dimensions)
	values[position] = 1
	return values
}

func TestUSearchPhase0NativeQuantization(t *testing.T) {
	library := embeddedTestLibrary(t)
	for _, backend := range []struct {
		name string
		run  func(*testing.T, string, USearchVectorOptions) int64
	}{
		{"sidecar", phase0Sidecar},
		{"embedded", phase0Embedded},
		{"collection", phase0Collection},
	} {
		t.Run(backend.name, func(t *testing.T) {
			baseline := backend.run(t, library, USearchVectorOptions{Quantization: VectorQuantizationF32})
			for _, quantization := range []VectorQuantization{VectorQuantizationF16, VectorQuantizationBF16, VectorQuantizationI8} {
				t.Run(string(quantization), func(t *testing.T) {
					size := backend.run(t, library, USearchVectorOptions{Quantization: quantization})
					if size <= 0 || size*4 >= baseline*3 {
						t.Fatalf("native bytes = %d, want less than 75%% of F32 (%d)", size, baseline)
					}
				})
			}
		})
	}
}

func phase0WriteVectors(t *testing.T, config Config, initial, checkpoint bool) {
	t.Helper()
	writer, err := OpenWriter(config)
	phase0Check(t, err)
	defer func() { phase0Check(t, writer.Close()) }()
	if initial {
		docs := make([]*Document, len(phase0IDs))
		for pos, id := range phase0IDs {
			docs[pos] = NewDocument(string(id)).AddField(NewVectorField(embeddedBenchField, phase0Vector(pos)))
		}
		phase0Check(t, writer.InsertMany(docs))
	} else {
		updated := NewDocument(string(phase0IDs[0])).AddField(NewVectorField(embeddedBenchField, phase0Vector(1)))
		phase0Check(t, writer.UpdateMany([]*Document{updated}))
		phase0Check(t, writer.Delete(phase0IDs[1]))
	}
	if checkpoint {
		phase0Check(t, writer.CheckpointVectors())
	}
}

func phase0ReadVectors(t *testing.T, config Config, updated bool, inspect func(*Reader)) {
	t.Helper()
	reader, err := OpenReader(config)
	phase0Check(t, err)
	defer func() { phase0Check(t, reader.Close()) }()
	axis, ids := 0, phase0IDs[:]
	if updated {
		axis, ids = 1, []Identifier{phase0IDs[0], phase0IDs[2]}
	}
	hits, err := reader.VectorSearch(context.Background(), embeddedBenchField, phase0Vector(axis), len(phase0IDs), nil)
	phase0Check(t, err)
	assertVectorIDs(t, hits, ids...)
	if len(hits) == 0 || hits[0].Score < 0.99 {
		t.Fatalf("expected an exact cosine match, got %v", hits)
	}
	if inspect != nil {
		inspect(reader)
	}
}

func phase0Sidecar(t *testing.T, library string, options USearchVectorOptions) int64 {
	t.Helper()
	root := t.TempDir()
	sidecar := filepath.Join(root, "vectors")
	config := DefaultConfig(filepath.Join(root, "text"))
	write := config.WithVectorBackend(NewUSearchVectorBackendWithOptions(sidecar, options).WithLibraryPath(library))
	read := config.WithVectorBackend(NewUSearchVectorBackendWithLibrary(sidecar, library))
	phase0WriteVectors(t, write, true, true)
	manifest, err := readUsearchManifest(sidecar)
	phase0Check(t, err)
	info, err := os.Stat(usearchGenerationFieldPath(sidecar, embeddedBenchField, manifest.Generation))
	phase0Check(t, err)
	phase0ReadVectors(t, read, false, nil)
	phase0WriteVectors(t, write, false, true)
	phase0ReadVectors(t, read, true, nil)
	return info.Size()
}

func phase0Embedded(t *testing.T, library string, options USearchVectorOptions) int64 {
	t.Helper()
	backend := NewEmbeddedUSearchVectorBackend().WithLibraryPath(library)
	config := DefaultConfig(t.TempDir())
	write, read := config.WithVectorBackend(backend.WithOptions(options)), config.WithVectorBackend(backend)
	phase0WriteVectors(t, write, true, false)
	var size int64
	phase0ReadVectors(t, read, false, func(reader *Reader) {
		source := reader.vector.(*embeddedUSearchVectorIndex).fields[embeddedBenchField][0].payload
		size = int64(len(source.Data))
		merged, err := backend.WithOptions(options).MergeVectorPayload(embeddedBenchField, []segment.VectorMergeInput{{
			Payload: source, NewDocNums: []uint64{0, math.MaxUint64, 1},
		}})
		phase0Check(t, err)
		if !slices.Equal(merged.DocIDs, []uint32{0, 1}) || len(merged.Data) == 0 {
			t.Fatalf("unexpected merged payload: %v, %d bytes", merged.DocIDs, len(merged.Data))
		}
	})
	phase0WriteVectors(t, write, false, false)
	phase0ReadVectors(t, read, true, nil)
	return size
}

func phase0CollectionSpace(t *testing.T, c *Collection) VectorSpaceSpec {
	t.Helper()
	spec := VectorSpaceSpec{ID: "phase-zero", Field: embeddedBenchField, Model: "native", ModelRevision: "1",
		Dims: phase0Dimensions, Similarity: VectorCosine}
	phase0Check(t, c.CreateVectorSpace(spec))
	docs := []*Document{
		NewDocument(string(phase0IDs[0])).AddField(NewKeywordField(phase0Group, phase0Selected)),
		NewDocument(string(phase0IDs[1])).AddField(NewKeywordField(phase0Group, phase0Selected)),
		NewDocument(string(phase0IDs[2])).AddField(NewKeywordField(phase0Group, "other")),
	}
	revisions, err := c.UpsertDocuments(docs)
	phase0Check(t, err)
	records := make([]VectorRecord, 0, len(revisions))
	for pos, revision := range revisions {
		records = append(records, VectorRecord{ID: revision.ID, Revision: revision.Revision, Vector: phase0Vector(pos)})
	}
	phase0Check(t, c.UpsertVectors(spec.ID, records))
	return spec
}

func phase0CollectionUpdate(t *testing.T, c *Collection) VectorRecord {
	t.Helper()
	doc := NewDocument(string(phase0IDs[0])).AddField(NewKeywordField(phase0Group, phase0Selected))
	revisions, err := c.UpsertDocuments([]*Document{doc})
	phase0Check(t, err)
	return VectorRecord{ID: revisions[0].ID, Revision: revisions[0].Revision, Vector: phase0Vector(1)}
}

func phase0Collection(t *testing.T, library string, options USearchVectorOptions) int64 {
	t.Helper()
	config := DefaultCollectionConfig(t.TempDir())
	config.LibraryPath, config.USearchOptions = library, options
	c, err := OpenCollection(config)
	phase0Check(t, err)
	t.Cleanup(func() { phase0Check(t, c.Close()) })
	spec := phase0CollectionSpace(t, c)
	metadata, err := loadCollectionVectorMetadata(c.config, c.spaces[spec.ID])
	phase0Check(t, err)
	read := config
	read.USearchOptions = USearchVectorOptions{}
	phase0ReadCollection(t, read, spec, 0, phase0IDs[:]...)
	record := phase0CollectionUpdate(t, c)
	phase0Check(t, c.DeleteDocuments(phase0IDs[1]))
	phase0Check(t, c.UpsertVectors(spec.ID, []VectorRecord{record}))
	phase0Check(t, c.CompactVectors(spec.ID))
	phase0ReadCollection(t, read, spec, 1, phase0IDs[0], phase0IDs[2])
	return metadata.IndexSize
}

func phase0ReadCollection(t *testing.T, config CollectionConfig, spec VectorSpaceSpec, axis int, ids ...Identifier) {
	t.Helper()
	reader, err := OpenCollectionReader(config, spec.ID)
	phase0Check(t, err)
	defer func() { phase0Check(t, reader.Close()) }()
	request := NewVectorSearchRequest(spec.Field, phase0Vector(axis)).SetK(len(phase0IDs))
	hits, err := reader.SearchVectorRequest(context.Background(), spec.ID, request)
	phase0Check(t, err)
	assertVectorIDs(t, hits, ids...)
	if len(hits) == 0 || hits[0].Score < 0.99 {
		t.Fatalf("expected an exact Collection cosine match, got %v", hits)
	}
}

func TestCollectionPhase0ExclusionAndReadOnlyGeneration(t *testing.T) {
	for _, storage := range []string{vectorBackendFlatName, vectorBackendUSearchName} {
		t.Run(storage, func(t *testing.T) {
			ctx := context.Background()
			config := DefaultCollectionConfig(t.TempDir())
			config.VectorStorage = storage
			if storage == vectorBackendUSearchName {
				config.LibraryPath = embeddedTestLibrary(t)
			}
			c, err := OpenCollection(config)
			phase0Check(t, err)
			defer func() { phase0Check(t, c.Close()) }()
			spec := phase0CollectionSpace(t, c)
			indexPath, _ := collectionGenerationFiles(collectionSpacePath(config.Path, spec.ID), c.spaces[spec.ID].Generation)
			record := phase0CollectionUpdate(t, c)
			reader, err := OpenCollectionReader(config, spec.ID)
			phase0Check(t, err)
			defer func() { phase0Check(t, reader.Close()) }()
			file := phase0CheckRevisionFilter(t, reader, spec, storage == vectorBackendUSearchName)
			phase0CheckConcurrentSearch(t, reader, spec)
			phase0Check(t, c.UpsertVectors(spec.ID, []VectorRecord{record}))
			phase0Check(t, c.CompactVectors(spec.ID))
			_, err = os.Stat(indexPath)
			phase0Check(t, err)
			phase0Check(t, reader.Close())
			if file != nil {
				if err := file.Close(); !errors.Is(err, os.ErrClosed) {
					t.Fatalf("mapped generation file still open: %v", err)
				}
			}
			maintenance, err := c.Maintain(ctx, spec.ID)
			phase0Check(t, err)
			if maintenance.RemovedGenerations != 1 {
				t.Fatalf("old generation not reclaimed: %+v", maintenance)
			}
			if _, err := os.Stat(indexPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("old generation file was not removed: %v", err)
			}
		})
	}
}

func phase0CheckRevisionFilter(t *testing.T, reader *CollectionReader, spec VectorSpaceSpec, native bool) *os.File {
	t.Helper()
	ctx := context.Background()
	view, err := reader.vectorReader(ctx, spec.ID)
	phase0Check(t, err)
	filtered := view.vector.(*collectionVectorView)
	if _, ok := filtered.excluded[phase0IDs[0]]; !ok || len(filtered.excluded) != 1 || filtered.allowed != nil {
		t.Fatalf("want a one-ID exclusion and no allowlist, got allowed=%v excluded=%v", filtered.allowed, filtered.excluded)
	}
	request := NewVectorSearchRequest(spec.Field, phase0Vector(0)).SetK(len(phase0IDs)).
		SetFilter(NewTermQuery(phase0Selected).SetField(phase0Group))
	hits, err := reader.SearchVectorRequest(ctx, spec.ID, request)
	phase0Check(t, err)
	assertVectorIDs(t, hits, phase0IDs[1])
	if !native {
		return nil
	}
	index := filtered.raw.(*usearchVectorIndex)
	if !index.readOnly || len(index.mappedViews) != 1 || len(index.mappedViews[0].mm) == 0 {
		t.Fatal("native reader did not open a read-only mapped view")
	}
	return index.mappedViews[0].file
}

func phase0CheckConcurrentSearch(t *testing.T, reader *CollectionReader, spec VectorSpaceSpec) {
	t.Helper()
	var wait sync.WaitGroup
	for range 16 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			request := NewVectorSearchRequest(spec.Field, phase0Vector(0)).SetK(len(phase0IDs))
			hits, err := reader.SearchVectorRequest(context.Background(), spec.ID, request)
			if err != nil || !slices.Equal(vectorIDs(hits), phase0IDs[1:]) {
				t.Errorf("concurrent exclusion search: got %v, err %v", hits, err)
			}
		}()
	}
	wait.Wait()
}

func TestCollectionPhase0FailedViewReleasesFile(t *testing.T) {
	config := DefaultCollectionConfig(t.TempDir())
	config.LibraryPath = embeddedTestLibrary(t)
	c, err := OpenCollection(config)
	phase0Check(t, err)
	defer func() { phase0Check(t, c.Close()) }()
	spec := phase0CollectionSpace(t, c)
	space := c.spaces[spec.ID]
	metadata, err := loadCollectionVectorMetadata(c.config, space)
	phase0Check(t, err)
	indexPath, _ := collectionGenerationFiles(collectionSpacePath(config.Path, spec.ID), space.Generation)
	valid, err := os.ReadFile(indexPath) // #nosec G703
	phase0Check(t, err)
	for _, test := range []struct {
		name        string
		data        []byte
		dims, count int
	}{
		{"empty", nil, spec.Dims, len(phase0IDs)},
		{"not native", []byte("bad index"), spec.Dims, len(phase0IDs)},
		{"wrong dimensions", valid, spec.Dims + 1, len(phase0IDs)},
		{"wrong count", valid, spec.Dims, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "generation.usearch")
			phase0Check(t, os.WriteFile(path, test.data, 0o600))
			mismatched := space
			mismatched.Spec.Dims = test.dims
			stored := *metadata
			if test.count == 0 {
				stored.Revisions = nil
			}
			opened, err := openCollectionUSearch(c.config, mismatched, &stored, path, "")
			if opened != nil {
				phase0Check(t, opened.Close())
			}
			if opened != nil || !errors.Is(err, ErrCollectionCorrupt) {
				t.Fatalf("invalid generation: want corruption error, got %v", err)
			}
			phase0Check(t, os.Remove(path)) // #nosec G703
		})
	}
}

type phase0SearchRecorder struct {
	usearchNativeAPI
	calls []string
}

func (r *phase0SearchRecorder) search(handle unsafe.Pointer, query []float32, count int,
	keys []uint64, distances []float32) (int32, int) {
	r.calls = append(r.calls, "search")
	return r.usearchNativeAPI.search(handle, query, count, keys, distances)
}

func (r *phase0SearchRecorder) searchFiltered(handle unsafe.Pointer, query []float32, count int,
	filter, keys []uint64, distances []float32) (int32, int) {
	r.calls = append(r.calls, "allowed")
	return r.usearchNativeAPI.searchFiltered(handle, query, count, filter, keys, distances)
}

func (r *phase0SearchRecorder) searchExcluded(handle unsafe.Pointer, query []float32, count int,
	filter, keys []uint64, distances []float32) (int32, int) {
	r.calls = append(r.calls, "excluded")
	return r.usearchNativeAPI.searchExcluded(handle, query, count, filter, keys, distances)
}

func TestEmbeddedUSearchPhase0DeletionPaths(t *testing.T) {
	reader := phase0EmbeddedDeletionReader(t)
	defer func() { phase0Check(t, reader.Close()) }()
	original := reader.vector.(*embeddedUSearchVectorIndex)
	base := original.fields[embeddedBenchField][0]
	docIDs := base.payload.DocIDs
	var nonVector uint32
	for _, docID := range docIDs {
		if docID != nonVector {
			break
		}
		nonVector++
	}
	query := phase0Vector(0)
	for _, test := range []struct {
		name, call string
		deleted    []uint32
		remaining  int
	}{
		{"sparse", "excluded", docIDs[:1], len(docIDs) - 1},
		{"non vector", "search", []uint32{nonVector}, len(docIDs)},
		{"dense", "allowed", docIDs[:15], len(docIDs) - 15},
		{"all", "", docIDs, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			seg := base
			seg.deleted = roaring.BitmapOf(test.deleted...)
			view := &embeddedUSearchVectorIndex{snapshot: original.snapshot,
				fields: map[string][]embeddedUSearchSegment{embeddedBenchField: {seg}}}
			want := referenceEmbeddedSearch(t, view, query, len(docIDs), nil, nil)
			recorder := &phase0SearchRecorder{usearchNativeAPI: base.api}
			view.fields[embeddedBenchField][0].api = recorder
			got, err := view.searchCandidates(embeddedBenchField, query, len(docIDs), nil, nil)
			phase0Check(t, err)
			assertSameHits(t, test.name, got, want)
			var calls []string
			if test.call != "" {
				calls = []string{test.call}
			}
			if len(got) != test.remaining || !slices.Equal(recorder.calls, calls) {
				t.Fatalf("hits = %d and native calls = %v, want %d and %q", len(got), recorder.calls, test.remaining, test.call)
			}
			if test.name == "sparse" {
				phase0CheckEmbeddedCombinedFilters(t, view, base, recorder, query)
			}
		})
	}
}

func phase0EmbeddedDeletionReader(t *testing.T) *Reader {
	t.Helper()
	library := embeddedTestLibrary(t)
	config := DefaultConfig(t.TempDir()).WithVectorBackend(NewEmbeddedUSearchVectorBackend().WithLibraryPath(library))
	func() {
		writer, err := OpenWriter(config)
		phase0Check(t, err)
		defer func() { phase0Check(t, writer.Close()) }()
		docs := []*Document{NewDocument("metadata-only")}
		for idx := range 24 {
			doc := NewDocument(string(embeddedDocID(idx))).AddField(NewVectorField(embeddedBenchField, phase0Vector(idx)))
			docs = append(docs, doc)
		}
		phase0Check(t, writer.InsertMany(docs))
	}()
	reader, err := OpenReader(config)
	phase0Check(t, err)
	return reader
}

func phase0CheckEmbeddedCombinedFilters(t *testing.T, view *embeddedUSearchVectorIndex, base embeddedUSearchSegment,
	recorder *phase0SearchRecorder, query []float32) {
	t.Helper()
	numbers := make([]uint64, 4)
	for pos := range numbers {
		numbers[pos] = base.offset + uint64(base.payload.DocIDs[pos])
	}
	ids, err := view.snapshot.DocumentIDs(numbers)
	phase0Check(t, err)
	allowedDocs := []uint64{numbers[0], numbers[1], numbers[3]}
	allowedIDs := map[Identifier]struct{}{Identifier(ids[0]): {}, Identifier(ids[1]): {}, Identifier(ids[2]): {}}
	recorder.calls = nil
	hits, err := view.searchCandidates(embeddedBenchField, query, 4, allowedIDs, allowedDocs)
	phase0Check(t, err)
	assertVectorIDs(t, hits, Identifier(ids[1]))
	if !slices.Equal(recorder.calls, []string{"allowed"}) {
		t.Fatalf("combined filter should use an allowlist, got %v", recorder.calls)
	}
}
