//go:build no_usearch

package bluge

import (
	"context"
	"strings"
	"testing"
)

func TestUSearchDisabledByBuildTag(t *testing.T) {
	if usearchNativeSupported {
		t.Fatal("expected usearchNativeSupported to be false under no_usearch")
	}

	if _, err := loadUSearchAPI(""); err == nil || !strings.Contains(err.Error(), "no_usearch") {
		t.Fatalf("loadUSearchAPI error = %v, want no_usearch disabled error", err)
	}

	backend := NewEmbeddedUSearchVectorBackend()
	if _, err := backend.HardwareAcceleration(); err == nil || !strings.Contains(err.Error(), "no_usearch") {
		t.Fatalf("HardwareAcceleration error = %v, want no_usearch disabled error", err)
	}

	cfg := DefaultCollectionConfig(t.TempDir())
	cfg.VectorStorage = vectorBackendFlatName
	c, err := OpenCollection(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := c.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
	}()

	spec := VectorSpaceSpec{
		ID:         "flat-v1",
		Field:      "embedding",
		Dims:       2,
		Similarity: VectorCosine,
		Storage:    vectorBackendFlatName,
	}
	if err := c.CreateVectorSpace(spec); err != nil {
		t.Fatal(err)
	}
	revs, err := c.UpsertDocuments([]*Document{collectionTestDoc("doc-1", "alpine static build")})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.UpsertVectors(spec.ID, []VectorRecord{
		{ID: revs[0].ID, Revision: revs[0].Revision, Vector: []float32{1, 0}},
	}); err != nil {
		t.Fatal(err)
	}
	r, err := c.Reader(spec.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := r.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
	}()
	hits, err := r.SearchVectorRequest(context.Background(), spec.ID,
		NewVectorSearchRequest(spec.Field, []float32{1, 0}).SetK(1))
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].ID != "doc-1" {
		t.Fatalf("unexpected flat search hits: %+v", hits)
	}
}
