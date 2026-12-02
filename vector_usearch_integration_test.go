//go:build (windows || linux || darwin) && (amd64 || arm64)

package bluge

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUSearchVectorBackend(t *testing.T) {
	libraryPath := os.Getenv(usearchLibraryPathEnv)
	if libraryPath == "" {
		t.Skip("set BLUGE_USEARCH_LIBRARY_PATH to run the native USearch integration test")
	}
	if _, err := os.Stat(libraryPath); err != nil {
		t.Fatalf("USearch native library is unavailable: %v", err)
	}

	root := t.TempDir()
	backend := NewUSearchVectorBackendWithLibrary(filepath.Join(root, "vectors"), libraryPath)
	config := DefaultConfig(filepath.Join(root, "index")).WithVectorBackend(backend)
	hardware, err := backend.HardwareAcceleration()
	if err != nil {
		t.Fatal(err)
	}
	if hardware.Compiled == "" || hardware.Available == "" {
		t.Fatalf("native hardware probe returned empty values: %+v", hardware)
	}

	writer, err := OpenWriter(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.InsertMany([]*Document{
		NewDocument("red").
			AddField(NewTextField("color", "red")).
			AddField(NewVectorField("embedding", []float32{1, 0})).
			AddField(NewVectorFieldWithSimilarity("dot", []float32{1, 0}, VectorDot)).
			AddField(NewVectorFieldWithSimilarity("l2", []float32{1, 0}, VectorL2)),
		NewDocument("blue").
			AddField(NewTextField("color", "blue")).
			AddField(NewVectorField("embedding", []float32{0, 1})).
			AddField(NewVectorFieldWithSimilarity("dot", []float32{0, 1}, VectorDot)).
			AddField(NewVectorFieldWithSimilarity("l2", []float32{0, 1}, VectorL2)),
		NewDocument("green").
			AddField(NewTextField("color", "green")),
	}); err != nil {
		t.Fatal(err)
	}

	reader, err := writer.Reader()
	if err != nil {
		_ = writer.Close()
		t.Fatal(err)
	}
	hits, err := reader.VectorSearch(context.Background(), "embedding", []float32{0.9, 0.1}, 2, nil)
	if err != nil {
		_ = reader.Close()
		_ = writer.Close()
		t.Fatal(err)
	}
	assertVectorIDs(t, hits, "red", "blue")
	dotHits, err := reader.VectorSearch(context.Background(), "dot", []float32{1, 0}, 2, nil)
	if err != nil {
		_ = reader.Close()
		_ = writer.Close()
		t.Fatal(err)
	}
	assertVectorIDs(t, dotHits, "red", "blue")
	if dotHits[0].Score < 0.99 {
		t.Fatalf("dot score was not converted from USearch distance: %v", dotHits)
	}
	l2Hits, err := reader.VectorSearch(context.Background(), "l2", []float32{1, 0}, 2, nil)
	if err != nil {
		_ = reader.Close()
		_ = writer.Close()
		t.Fatal(err)
	}
	assertVectorIDs(t, l2Hits, "red", "blue")
	if l2Hits[0].Score > 0.001 {
		t.Fatalf("L2 score was not converted from USearch distance: %v", l2Hits)
	}
	filtered, err := reader.VectorSearch(context.Background(), "embedding", []float32{0.9, 0.1}, 2,
		NewTermQuery("blue").SetField("color"))
	if err != nil {
		_ = reader.Close()
		_ = writer.Close()
		t.Fatal(err)
	}
	assertVectorIDs(t, filtered, "blue")
	withoutVector, err := reader.VectorSearch(context.Background(), "embedding", []float32{0.9, 0.1}, 2,
		NewTermQuery("green").SetField("color"))
	if err != nil {
		_ = reader.Close()
		_ = writer.Close()
		t.Fatal(err)
	}
	assertVectorIDs(t, withoutVector)
	if err := reader.Close(); err != nil {
		_ = writer.Close()
		t.Fatal(err)
	}

	if err := writer.UpdateMany([]*Document{NewDocument("red").
		AddField(NewTextField("color", "red")).
		AddField(NewVectorField("embedding", []float32{0, 1}))}); err != nil {
		t.Fatal(err)
	}
	if err := writer.Delete(Identifier("blue")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Update(Identifier("red"), NewDocument("red").
		AddField(NewVectorField("embedding", []float32{0, 1}))); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	logPath := usearchDeltaPath(backend.path, 0)
	if _, err := os.Stat(logPath); err != nil {
		t.Fatal(err)
	}
	checkReader := func() float64 {
		t.Helper()
		reader, err := OpenReader(config)
		if err != nil {
			t.Fatal(err)
		}
		hits, err := reader.VectorSearch(context.Background(), "embedding", []float32{0, 1}, 2, nil)
		if err := errors.Join(err, reader.Close()); err != nil {
			t.Fatal(err)
		}
		assertVectorIDs(t, hits, "red")
		if hits[0].Score < 0.99 {
			t.Fatalf("unexpected replayed cosine score: %v", hits)
		}
		return hits[0].Score
	}
	beforeScore := checkReader()
	writer, err = OpenWriter(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(writer.CheckpointVectors(), writer.Close()); err != nil {
		t.Fatal(err)
	}
	manifest, err := readUsearchManifest(backend.path)
	if err != nil || manifest.Generation != 1 || manifest.DeltaSeq != 4 {
		t.Fatalf("unexpected checkpoint manifest: %+v, error: %v", manifest, err)
	}
	if _, err := os.Stat(logPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("old native delta log remains: %v", err)
	}
	if got := checkReader(); got != beforeScore {
		t.Fatalf("cosine score changed across checkpoint: %g -> %g", beforeScore, got)
	}
}

func TestEmbeddedUSearchVectorBackend(t *testing.T) {
	libraryPath := os.Getenv(usearchLibraryPathEnv)
	if libraryPath == "" {
		t.Skip("set BLUGE_USEARCH_LIBRARY_PATH to run the native USearch integration test")
	}
	if _, err := os.Stat(libraryPath); err != nil {
		t.Fatalf("USearch native library is unavailable: %v", err)
	}

	root := t.TempDir()
	indexPath := filepath.Join(root, "index")
	backend := NewEmbeddedUSearchVectorBackend().WithLibraryPath(libraryPath)
	config := DefaultConfig(indexPath).WithVectorBackend(backend)

	writer, err := OpenWriter(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.InsertMany([]*Document{
		NewDocument("red").
			AddField(NewTextField("color", "red apple")).
			AddField(NewKeywordField("kind", "fruit")).
			AddField(NewVectorField("embedding", []float32{1, 0})),
		NewDocument("blue").
			AddField(NewTextField("color", "blue car")).
			AddField(NewKeywordField("kind", "vehicle")).
			AddField(NewVectorField("embedding", []float32{0, 1})),
		NewDocument("green").
			AddField(NewTextField("color", "green note")).
			AddField(NewKeywordField("kind", "metadata")),
	}); err != nil {
		t.Fatal(err)
	}

	reader, err := writer.Reader()
	if err != nil {
		_ = writer.Close()
		t.Fatal(err)
	}
	hits, err := reader.VectorSearch(context.Background(), "embedding", []float32{0.9, 0.1}, 2, nil)
	if err != nil {
		_ = reader.Close()
		_ = writer.Close()
		t.Fatal(err)
	}
	assertVectorIDs(t, hits, "red", "blue")
	filtered, err := reader.VectorSearch(context.Background(), "embedding", []float32{0.9, 0.1}, 2,
		NewTermQuery("vehicle").SetField("kind"))
	if err != nil {
		_ = reader.Close()
		_ = writer.Close()
		t.Fatal(err)
	}
	assertVectorIDs(t, filtered, "blue")
	withoutVector, err := reader.VectorSearch(context.Background(), "embedding", []float32{0.9, 0.1}, 2,
		NewTermQuery("metadata").SetField("kind"))
	if err != nil {
		_ = reader.Close()
		_ = writer.Close()
		t.Fatal(err)
	}
	assertVectorIDs(t, withoutVector)
	hybrid, err := reader.HybridSearch(context.Background(), NewHybridSearchRequest(
		NewMatchQuery("apple").SetField("color"),
		NewVectorSearchRequest("embedding", []float32{0, 1}),
	).SetK(2).SetFusion(HybridFusionRRF))
	if err != nil {
		_ = reader.Close()
		_ = writer.Close()
		t.Fatal(err)
	}
	if len(hybrid) != 2 || hybrid[0].ID != "red" {
		t.Fatalf("unexpected embedded hybrid results: %v", hybrid)
	}
	if err := reader.Close(); err != nil {
		_ = writer.Close()
		t.Fatal(err)
	}

	if err := writer.UpdateMany([]*Document{NewDocument("red").
		AddField(NewTextField("color", "red apple updated")).
		AddField(NewKeywordField("kind", "fruit")).
		AddField(NewVectorField("embedding", []float32{0, 1}))}); err != nil {
		t.Fatal(err)
	}
	if err := writer.Delete(Identifier("blue")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	reader, err = OpenReader(config)
	if err != nil {
		t.Fatal(err)
	}
	hits, err = reader.VectorSearch(context.Background(), "embedding", []float32{0, 1}, 2, nil)
	if err != nil {
		_ = reader.Close()
		t.Fatal(err)
	}
	assertVectorIDs(t, hits, "red")
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}

	var sidecars []string
	err = filepath.Walk(root, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !info.IsDir() && strings.HasSuffix(info.Name(), ".usearch") {
			sidecars = append(sidecars, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(sidecars) != 0 {
		t.Fatalf("embedded backend created sidecar files: %v", sidecars)
	}

	t.Setenv(usearchLibraryPathEnv, "")
	missingConfig := DefaultConfig(indexPath).WithVectorBackend(
		backend.WithLibraryPath(filepath.Join(root, "missing-"+usearchLibraryName())))
	if _, err := OpenReader(missingConfig); !errors.Is(err, ErrVectorUnsupported) {
		t.Fatalf("expected native library error, got %v", err)
	}

	offlineRoot := filepath.Join(root, "offline")
	offlineConfig := DefaultConfig(offlineRoot).WithVectorBackend(
		NewEmbeddedUSearchVectorBackend().WithLibraryPath(libraryPath))
	offline, err := OpenOfflineWriter(offlineConfig, 2, 2)
	if err != nil {
		t.Fatal(err)
	}
	if err := offline.InsertMany([]*Document{
		NewDocument("offline-red").AddField(NewVectorField("embedding", []float32{1, 0})),
		NewDocument("offline-blue").AddField(NewVectorField("embedding", []float32{0, 1})),
		NewDocument("offline-green").AddField(NewVectorField("embedding", []float32{0.8, 0.2})),
	}); err != nil {
		_ = offline.Close()
		t.Fatal(err)
	}
	if err := offline.Close(); err != nil {
		t.Fatal(err)
	}
	offlineReader, err := OpenReader(offlineConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer offlineReader.Close()
	hits, err = offlineReader.VectorSearch(context.Background(), "embedding", []float32{1, 0}, 3, nil)
	if err != nil {
		t.Fatal(err)
	}
	assertVectorIDs(t, hits, "offline-red", "offline-green", "offline-blue")
}

func TestEmbeddedSchemaRejectsChangesAcrossBatchesAndReopen(t *testing.T) {
	backend := NewEmbeddedUSearchVectorBackend().WithLibraryPath(embeddedTestLibrary(t))
	config := DefaultConfig(t.TempDir()).WithVectorBackend(backend)
	for round := 0; round < 2; round++ {
		writer, err := OpenWriter(config)
		if err != nil {
			t.Fatal(err)
		}
		if round == 0 {
			err = writer.Insert(NewDocument("valid").AddField(
				NewVectorField("embedding", []float32{1, 0})))
			if err != nil {
				_ = writer.Close()
				t.Fatal(err)
			}
		}
		err = writer.Insert(NewDocument("invalid-dims").AddField(
			NewVectorField("embedding", []float32{1, 0, 0})))
		if !errors.Is(err, ErrVectorInvalidDimension) {
			_ = writer.Close()
			t.Fatalf("round %d: expected dimension error, got %v", round, err)
		}
		err = writer.Insert(NewDocument("invalid-metric").AddField(
			NewVectorFieldWithSimilarity("embedding", []float32{1, 0}, VectorL2)))
		if !errors.Is(err, ErrVectorInvalidField) {
			_ = writer.Close()
			t.Fatalf("round %d: expected similarity error, got %v", round, err)
		}
		reader, err := writer.Reader()
		if err != nil {
			_ = writer.Close()
			t.Fatal(err)
		}
		count, countErr := reader.Count()
		_ = reader.Close()
		closeErr := writer.Close()
		if countErr != nil || closeErr != nil {
			t.Fatal(errors.Join(countErr, closeErr))
		}
		if count != 1 {
			t.Fatalf("round %d: invalid vector changed text count to %d", round, count)
		}
	}
}
