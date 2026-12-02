package bluge_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/fy0/bluge"
)

const (
	exampleCollectionFlat      = "flat"
	exampleCollectionEmbedding = "embedding"
	exampleCollectionBody      = "body"
	exampleCollectionInputV1   = "v1"
)

func mustExampleCollection(err error) {
	if err != nil {
		panic(err)
	}
}

func exampleCollectionTempDir(prefix string) (string, func()) {
	dir, err := os.MkdirTemp("", prefix)
	mustExampleCollection(err)
	return dir, func() { mustExampleCollection(os.RemoveAll(dir)) }
}

func exampleCollectionConfig(dir string) bluge.CollectionConfig {
	cfg := bluge.DefaultCollectionConfig(dir)
	// These examples use exact Flat search and need no native USearch library.
	cfg.VectorStorage = exampleCollectionFlat
	return cfg
}

func exampleCollectionRecords(revisions []bluge.DocumentRevision, vectors [][]float32) []bluge.VectorRecord {
	records := make([]bluge.VectorRecord, len(revisions))
	for idx, rev := range revisions {
		records[idx] = bluge.VectorRecord{ID: rev.ID, Revision: rev.Revision, Vector: vectors[idx]}
	}
	return records
}

// ExampleCollection_bulkIngest demonstrates cold-start bulk ingestion:
// write text in batches, then send one vector batch large enough to bypass Delta.
func ExampleCollection_bulkIngest() {
	dir, cleanup := exampleCollectionTempDir("bluge-col-bulk-*")
	defer cleanup()

	cfg := exampleCollectionConfig(dir)
	cfg.DeltaMaxRecords = 3 // The six-vector batch below bypasses Delta.
	col, err := bluge.OpenCollection(cfg)
	mustExampleCollection(err)
	defer func() { mustExampleCollection(col.Close()) }()

	spec := bluge.VectorSpaceSpec{
		ID:            "bge-v1",
		Field:         exampleCollectionEmbedding,
		Model:         "bge-base",
		ModelRevision: "1",
		Dims:          2,
		Similarity:    bluge.VectorCosine,
	}
	mustExampleCollection(col.CreateVectorSpace(spec))

	// 1. Ingest text chunks in batches (BM25 only, no vector work yet).
	var revisions []bluge.DocumentRevision
	for batchStart := 0; batchStart < 6; batchStart += 3 {
		docs := make([]*bluge.Document, 0, 3)
		for idx := batchStart; idx < batchStart+3; idx++ {
			id := fmt.Sprintf("chunk-%d", idx)
			docs = append(docs, bluge.NewDocument(id).AddField(bluge.NewTextField(exampleCollectionBody, "rag chunk "+id)))
		}
		batchRevs, upsertErr := col.UpsertDocuments(docs)
		mustExampleCollection(upsertErr)
		revisions = append(revisions, batchRevs...)
	}

	// 2. Publish embeddings in one bulk UpsertVectors call (direct generation 1).
	vectors := [][]float32{
		{0.0, 1.0}, {0.2, 0.98}, {1.0, 0.0},
		{0.8, 0.6}, {0.5, 0.86}, {0.1, 0.99},
	}
	mustExampleCollection(col.UpsertVectors(spec.ID, exampleCollectionRecords(revisions, vectors)))

	reader, err := col.Reader(spec.ID)
	mustExampleCollection(err)
	defer func() { mustExampleCollection(reader.Close()) }()

	ctx := context.Background()
	status, err := reader.VectorStatus(ctx, spec.ID)
	mustExampleCollection(err)
	hits, err := reader.SearchVectorRequest(ctx, spec.ID, bluge.NewVectorSearchRequest(spec.Field, []float32{1, 0}).SetK(2))
	mustExampleCollection(err)

	fmt.Printf("gen=%d valid=%d\n", status.Generation, status.ValidVectors)
	for _, hit := range hits {
		fmt.Printf("%s %.2f\n", hit.ID, hit.Score)
	}

	// Output:
	// gen=1 valid=6
	// chunk-2 1.00
	// chunk-3 0.80
}

// ExampleCollection_streamingIngest demonstrates multi-part streaming ingestion.
// A small initial batch goes straight to Delta. Overflow builds parts, and later
// publications share full parts instead of rewriting the entire corpus.
func ExampleCollection_streamingIngest() {
	dir, cleanup := exampleCollectionTempDir("bluge-col-stream-*")
	defer cleanup()

	importCfg := exampleCollectionConfig(dir)
	importCfg.DeltaMaxRecords = 2 // Force overflow with tiny batches in this example.

	col, err := bluge.OpenCollection(importCfg)
	mustExampleCollection(err)
	defer func() { mustExampleCollection(col.Close()) }()

	spec := bluge.VectorSpaceSpec{
		ID:                "embed-v1",
		Field:             exampleCollectionEmbedding,
		Model:             "embed",
		ModelRevision:     "1",
		Dims:              2,
		Similarity:        bluge.VectorCosine,
		SegmentMaxVectors: 4, // In production, start with bluge.DefaultCollectionMultiSegmentMaxVectors.
	}
	mustExampleCollection(col.CreateVectorSpace(spec))

	allVectors := [][]float32{
		{0.0, 1.0}, {0.1, 0.99},
		{0.2, 0.98}, {1.0, 0.0},
		{0.8, 0.6}, {0.3, 0.95},
	}
	for start := 0; start < len(allVectors); start += 2 {
		docs := make([]*bluge.Document, 2)
		for idx := range docs {
			id := fmt.Sprintf("doc-%d", start+idx)
			docs[idx] = bluge.NewDocument(id).AddField(bluge.NewTextField(exampleCollectionBody, "stream "+id))
		}
		revs, upsertErr := col.UpsertDocuments(docs)
		mustExampleCollection(upsertErr)
		mustExampleCollection(col.UpsertVectors(spec.ID, exampleCollectionRecords(revs, allVectors[start:start+2])))
	}

	ctx := context.Background()
	rBefore, err := col.Reader(spec.ID)
	mustExampleCollection(err)
	before, err := rBefore.VectorStatus(ctx, spec.ID)
	mustExampleCollection(err)
	mustExampleCollection(rBefore.Close())

	// Publish the remaining Delta as a tail part, sharing the existing full part.
	mustExampleCollection(col.CompactVectors(spec.ID))
	mustExampleCollection(col.Close())

	reader, err := bluge.OpenCollectionReader(exampleCollectionConfig(dir), spec.ID)
	mustExampleCollection(err)
	defer func() { mustExampleCollection(reader.Close()) }()

	after, err := reader.VectorStatus(ctx, spec.ID)
	mustExampleCollection(err)
	hits, err := reader.SearchVectorRequest(ctx, spec.ID, bluge.NewVectorSearchRequest(spec.Field, []float32{1, 0}).SetK(2))
	mustExampleCollection(err)

	fmt.Printf("before: gen=%d valid=%d\n", before.Generation, before.ValidVectors)
	fmt.Printf("after: gen=%d valid=%d\n", after.Generation, after.ValidVectors)
	for _, hit := range hits {
		fmt.Printf("%s %.2f\n", hit.ID, hit.Score)
	}

	// Output:
	// before: gen=2 valid=6
	// after: gen=3 valid=6
	// doc-3 1.00
	// doc-4 0.80
}

// ExampleCollection_pendingBackfill demonstrates resumable pagination over PendingVectors
// and explicit embedding-input versions so metadata-only updates skip re-embedding.
func ExampleCollection_pendingBackfill() {
	dir, cleanup := exampleCollectionTempDir("bluge-col-pending-*")
	defer cleanup()

	col, err := bluge.OpenCollection(exampleCollectionConfig(dir))
	mustExampleCollection(err)
	defer func() { mustExampleCollection(col.Close()) }()

	spec := bluge.VectorSpaceSpec{
		ID:            "bge-v1",
		Field:         exampleCollectionEmbedding,
		Model:         "bge-base",
		ModelRevision: "1",
		Dims:          2,
		Similarity:    bluge.VectorCosine,
	}
	mustExampleCollection(col.CreateVectorSpace(spec))

	docs := make([]*bluge.Document, 4)
	versions := make([]string, 4)
	for idx := range docs {
		id := fmt.Sprintf("doc-%d", idx+1)
		docs[idx] = bluge.NewDocument(id).
			AddField(bluge.NewTextField(exampleCollectionBody, "content "+id)).
			AddField(bluge.NewKeywordField("tag", "draft"))
		versions[idx] = exampleCollectionInputV1
	}
	_, err = col.UpsertDocuments(docs, versions...)
	mustExampleCollection(err)

	// Paginate PendingVectors in batches of 2 and backfill embeddings.
	ctx := context.Background()
	pages := exampleCollectionBackfill(ctx, col, spec.ID)

	// Metadata-only update reusing version "v1" preserves existing vectors.
	metaOnly := bluge.NewDocument("doc-1").
		AddField(bluge.NewTextField(exampleCollectionBody, "content doc-1")).
		AddField(bluge.NewKeywordField("tag", "published"))
	_, err = col.UpsertDocuments([]*bluge.Document{metaOnly}, exampleCollectionInputV1)
	mustExampleCollection(err)

	stMeta := exampleCollectionStatus(ctx, col, spec.ID)

	// Content change bumps version to "v2", marking only doc-2 pending.
	changed := bluge.NewDocument("doc-2").
		AddField(bluge.NewTextField(exampleCollectionBody, "updated content doc-2")).
		AddField(bluge.NewKeywordField("tag", "published"))
	_, err = col.UpsertDocuments([]*bluge.Document{changed}, "v2")
	mustExampleCollection(err)

	reader, err := col.Reader(spec.ID)
	mustExampleCollection(err)
	defer func() { mustExampleCollection(reader.Close()) }()
	staleList, err := reader.PendingVectors(ctx, spec.ID, "", 10)
	mustExampleCollection(err)

	names := make([]string, len(staleList))
	for idx, item := range staleList {
		names[idx] = fmt.Sprintf("%s@%s", item.ID, item.Revision)
	}
	fmt.Printf("backfill pages=%d\n", pages)
	fmt.Printf("after metadata update: valid=%d pending=%d stale=%d\n",
		stMeta.ValidVectors, stMeta.PendingVectors, stMeta.StaleVectors)
	fmt.Printf("pending after content change: %s\n", strings.Join(names, ","))

	// Output:
	// backfill pages=2
	// after metadata update: valid=4 pending=0 stale=0
	// pending after content change: doc-2@v2
}

func exampleCollectionBackfill(ctx context.Context, col *bluge.Collection, spaceID string) int {
	reader, err := col.Reader(spaceID)
	mustExampleCollection(err)
	defer func() { mustExampleCollection(reader.Close()) }()
	pages := 0
	var after bluge.Identifier
	for {
		pending, pendErr := reader.PendingVectors(ctx, spaceID, after, 2)
		mustExampleCollection(pendErr)
		if len(pending) == 0 {
			return pages
		}
		pages++
		recs := make([]bluge.VectorRecord, len(pending))
		for idx, item := range pending {
			recs[idx] = bluge.VectorRecord{ID: item.ID, Revision: item.Revision, Vector: []float32{1, 0}}
		}
		mustExampleCollection(col.UpsertVectors(spaceID, recs))
		after = pending[len(pending)-1].ID
	}
}

func exampleCollectionStatus(ctx context.Context, col *bluge.Collection, spaceID string) bluge.VectorSpaceStatus {
	reader, err := col.Reader(spaceID)
	mustExampleCollection(err)
	defer func() { mustExampleCollection(reader.Close()) }()
	status, err := reader.VectorStatus(ctx, spaceID)
	mustExampleCollection(err)
	return status
}

// ExampleCollection_multiSpaceAndCompaction demonstrates independent multi-model spaces,
// selective Reader pinning, and monitoring StaleVectors to trigger CompactVectors after deletes.
func ExampleCollection_multiSpaceAndCompaction() {
	dir, cleanup := exampleCollectionTempDir("bluge-col-multi-*")
	defer cleanup()

	col, err := bluge.OpenCollection(exampleCollectionConfig(dir))
	mustExampleCollection(err)
	defer func() { mustExampleCollection(col.Close()) }()

	spaceA := bluge.VectorSpaceSpec{
		ID: "space-a", Field: exampleCollectionEmbedding, Model: "model-a", ModelRevision: "1",
		Dims: 3, Similarity: bluge.VectorCosine, Storage: exampleCollectionFlat,
	}
	spaceB := bluge.VectorSpaceSpec{
		ID: "space-b", Field: "title_vec", Model: "model-b", ModelRevision: "1",
		Dims: 2, Similarity: bluge.VectorDot, Storage: exampleCollectionFlat,
	}
	mustExampleCollection(col.CreateVectorSpace(spaceA))
	mustExampleCollection(col.CreateVectorSpace(spaceB))

	docs := make([]*bluge.Document, 5)
	for idx := range docs {
		id := fmt.Sprintf("item-%d", idx+1)
		docs[idx] = bluge.NewDocument(id).AddField(bluge.NewTextField(exampleCollectionBody, "entry "+id))
	}
	revs, err := col.UpsertDocuments(docs)
	mustExampleCollection(err)

	recsA := make([]bluge.VectorRecord, len(revs))
	recsB := make([]bluge.VectorRecord, len(revs))
	for idx, rev := range revs {
		recsA[idx] = bluge.VectorRecord{ID: rev.ID, Revision: rev.Revision, Vector: []float32{1, float32(idx), 0}}
		recsB[idx] = bluge.VectorRecord{ID: rev.ID, Revision: rev.Revision, Vector: []float32{float32(idx + 1), 1}}
	}
	mustExampleCollection(col.UpsertVectors(spaceA.ID, recsA))
	mustExampleCollection(col.UpsertVectors(spaceB.ID, recsB))

	ctx := context.Background()
	// Select and pin only space-a; querying unselected space-b returns ErrVectorSpaceNotFound.
	onlyA, err := col.Reader(spaceA.ID)
	mustExampleCollection(err)
	_, unselectedErr := onlyA.VectorStatus(ctx, spaceB.ID)
	mustExampleCollection(onlyA.Close())

	// Delete 3 of 5 documents and inspect stale ratio before compacting.
	mustExampleCollection(col.DeleteDocuments("item-1", "item-2", "item-3"))

	stBefore := exampleCollectionStatus(ctx, col, spaceA.ID)

	total := stBefore.ValidVectors + stBefore.StaleVectors
	if total > 0 && stBefore.StaleVectors*10 >= total*3 {
		mustExampleCollection(col.CompactVectors())
	}

	stAfterA := exampleCollectionStatus(ctx, col, spaceA.ID)
	stAfterB := exampleCollectionStatus(ctx, col, spaceB.ID)

	fmt.Printf("unselected space-b: %v\n", errors.Is(unselectedErr, bluge.ErrVectorSpaceNotFound))
	fmt.Printf("before compact: gen=%d docs=%d valid=%d stale=%d\n",
		stBefore.Generation, stBefore.Documents, stBefore.ValidVectors, stBefore.StaleVectors)
	fmt.Printf("after compact: a(gen=%d valid=%d stale=%d) b(gen=%d valid=%d stale=%d)\n",
		stAfterA.Generation, stAfterA.ValidVectors, stAfterA.StaleVectors,
		stAfterB.Generation, stAfterB.ValidVectors, stAfterB.StaleVectors)

	// Output:
	// unselected space-b: true
	// before compact: gen=1 docs=2 valid=2 stale=3
	// after compact: a(gen=2 valid=2 stale=0) b(gen=2 valid=2 stale=0)
}
