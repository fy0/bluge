package bluge

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/fy0/bluge/index/mergeplan"
)

const (
	collectionV5Documents     = 80
	collectionV5HeapDocuments = 5_000
	collectionV5Group         = "matrix_group"
	collectionV5Text          = "matrix"
	collectionV5Broad         = "broad"
	collectionV5Sparse        = "sparse"
)

func TestCollectionV5StorageMatrix(t *testing.T) {
	for _, test := range []struct {
		name string
		spec VectorSpaceSpec
	}{
		{"flat-single", VectorSpaceSpec{Storage: vectorBackendFlatName}},
		{"flat-multi", VectorSpaceSpec{Storage: vectorBackendFlatName, SegmentMaxVectors: 16}},
		{"usearch-single", VectorSpaceSpec{Storage: vectorBackendUSearchName, Quantization: VectorQuantizationBF16}},
		{"usearch-multi-hybrid", VectorSpaceSpec{
			Storage: vectorBackendUSearchName, Quantization: VectorQuantizationBF16, SegmentMaxVectors: 32, FlatThreshold: 12,
		}},
	} {
		t.Run(test.name, func(t *testing.T) { collectionV5RunMatrix(t, test.spec) })
	}
}

func collectionV5RunMatrix(t *testing.T, spec VectorSpaceSpec) {
	t.Helper()
	ctx := context.Background()
	config := DefaultCollectionConfig(t.TempDir())
	if spec.Storage == vectorBackendUSearchName {
		config.LibraryPath = deltaLibrary(t)
		config.USearchOptions.Connectivity = collectionV5Documents
		config.USearchOptions.ExpansionSearch = 128
	}
	probe := &collectionEngineStoredProbe{Field: NewStoredOnlyField("matrix_probe", nil)}
	config.TextConfig = config.TextConfig.WithVirtualField(probe)
	config.TextConfig.indexConfig.MergePlanOptions.CalcBudget = func(int64, int64, *mergeplan.Options) int { return math.MaxInt }
	config.DeltaMaxRecords = 4
	writer := deltaOpenWriter(t, config)
	spec.ID, spec.Dims, spec.Similarity = deltaTestSpace, 2, VectorL2
	deltaCheck(t, writer.CreateVectorSpace(spec))
	collectionV5Stream(t, writer, spec)
	collectionV5Mutate(t, writer)

	pinned := deltaRead(t, writer)
	old := pinned.spaces[deltaTestSpace].active()
	if old.DeltaRecords != 2 {
		t.Fatalf("updates should be in Delta: %+v", old)
	}
	collectionEngineStatus(t, pinned, collectionV5Documents-2, collectionV5Documents-2, 0, 2)
	before := collectionV5Search(t, pinned)
	collectionV5CheckFilters(t, pinned)

	deltaCheck(t, writer.CompactVectors(deltaTestSpace))
	current := deltaCheckState(t, writer, old.ID+1, 0)
	if spec.SegmentMaxVectors != 0 && !slices.Contains(current.Parts, old.Parts[1]) {
		t.Fatalf("compaction did not share the untouched part %d", old.Parts[1].ID)
	}
	maintenance, err := writer.Maintain(ctx, deltaTestSpace)
	deltaCheck(t, err)
	if maintenance.PinnedGenerations != 1 {
		t.Fatalf("old snapshot not pinned: %+v", maintenance)
	}
	deltaCheck(t, VerifyCollection(ctx, config, deltaTestSpace))
	collectionV5Search(t, pinned)
	deltaCheck(t, writer.Close())
	collectionV5CheckCold(t, config, probe, current, before)
	deltaCheck(t, pinned.Close())
	collectionV5CheckGC(t, config, current)
}

func collectionV5Stream(t *testing.T, writer *Collection, spec VectorSpaceSpec) {
	t.Helper()
	collectionV5WriteRange(t, writer, 0, 4)
	first := deltaCheckState(t, writer, 1, 4)
	if first.Parts == nil || len(first.Parts) != 0 || first.SyncedTextEpoch == 0 {
		t.Fatalf("want a synced Delta-only first generation: %+v", first)
	}
	_, lastPart, err := collectionDiskIDs(collectionSpacePath(writer.config.Path, deltaTestSpace))
	deltaCheck(t, err)
	if lastPart != 0 {
		t.Fatalf("cold start wrote part %d instead of just Delta", lastPart)
	}
	collectionV5WriteRange(t, writer, 4, 32)
	full := deltaCheckState(t, writer, 2, 0).Parts
	collectionV5WriteRange(t, writer, 32, 64)
	second := deltaCheckState(t, writer, 3, 0).Parts
	if spec.SegmentMaxVectors != 0 && !slices.Equal(full, second[:min(len(full), len(second))]) {
		t.Fatalf("overflow rewrote full parts: %v -> %v", full, second)
	}
	collectionV5WriteRange(t, writer, 64, 72)
	tail := deltaCheckState(t, writer, 4, 0).Parts
	if spec.FlatThreshold != 0 {
		collectionV5CheckMixedTail(t, writer, tail)
	}
	collectionV5WriteRange(t, writer, 72, collectionV5Documents)
	parts := deltaCheckState(t, writer, 5, 0).Parts
	switch spec.SegmentMaxVectors {
	case 0:
		collectionV5CheckParts(t, parts, spec.Storage, collectionV5Documents)
	case 16:
		collectionV5CheckParts(t, parts, spec.Storage, 16, 16, 16, 16, 16)
	case 32:
		collectionV5CheckParts(t, parts, vectorBackendUSearchName, 32, 32, 16)
	}
	if spec.SegmentMaxVectors != 0 && !slices.Equal(second, parts[:len(parts)-1]) {
		t.Fatalf("growing the tail rewrote full parts: %v -> %v", second, parts)
	}
}

func collectionV5CheckMixedTail(t *testing.T, writer *Collection, parts []collectionPartRef) {
	t.Helper()
	if len(parts) != 3 || parts[2].Format != vectorBackendFlatName || parts[2].Count != 8 {
		t.Fatalf("want a Flat tail below the threshold: %v", parts)
	}
	collectionV5CheckParts(t, parts[:2], vectorBackendUSearchName, 32, 32)
	reader := deltaRead(t, writer)
	defer func() { deltaCheck(t, reader.Close()) }()
	request := NewVectorSearchRequest(collectionVectorField, []float32{66.5, 1}).SetK(2)
	hits, err := reader.SearchVectorRequest(context.Background(), deltaTestSpace, request)
	deltaCheck(t, err)
	assertVectorIDs(t, hits, collectionV5ID(63), collectionV5ID(64))
}

func collectionV5CheckParts(t *testing.T, parts []collectionPartRef, format string, counts ...uint32) {
	t.Helper()
	if len(parts) != len(counts) {
		t.Fatalf("parts = %v, want counts %v", parts, counts)
		return
	}
	for pos := 0; pos < len(parts) && pos < len(counts); pos++ {
		part := parts[pos]
		want := counts[pos]
		if part.Format != format || part.Count != want {
			t.Fatalf("part %d = %+v, want %s with %d vectors", pos, part, format, want)
		}
	}
}

func collectionV5ID(pos int) Identifier { return Identifier(fmt.Sprintf("matrix-%02d", pos)) }

func collectionV5Matches(term string, pos int) bool {
	switch term {
	case collectionV5Broad:
		return pos%4 != 0
	case collectionV5Sparse:
		return pos%4 == 1
	default:
		return true
	}
}

func collectionV5Doc(pos int) *Document {
	doc := collectionTestDoc(string(collectionV5ID(pos)), collectionV5Text)
	for _, term := range []string{collectionV5Broad, collectionV5Sparse} {
		if collectionV5Matches(term, pos) {
			doc.AddField(NewKeywordField(collectionV5Group, term))
		}
	}
	return doc
}

func collectionV5WriteRange(t *testing.T, writer *Collection, from, to int) {
	t.Helper()
	docs := make([]*Document, to-from)
	for pos := range docs {
		docs[pos] = collectionV5Doc(from + pos)
	}
	collectionV5Write(t, writer, docs, from+3)
}

func collectionV5Write(t *testing.T, writer *Collection, docs []*Document, firstCoordinate int) {
	t.Helper()
	revisions, err := writer.UpsertDocuments(docs)
	deltaCheck(t, err)
	records := make([]VectorRecord, len(revisions))
	for pos, revision := range revisions {
		records[pos] = VectorRecord{ID: revision.ID, Revision: revision.Revision, Vector: []float32{float32(firstCoordinate + pos), 1}}
	}
	deltaCheck(t, writer.UpsertVectors(deltaTestSpace, records))
}

func collectionV5Mutate(t *testing.T, writer *Collection) {
	t.Helper()
	collectionV5Write(t, writer, []*Document{collectionV5Doc(65), collectionV5Doc(1)}, 1)
	deltaCheck(t, writer.DeleteDocuments(collectionV5ID(2), collectionV5ID(66)))
}

func collectionV5Expected(term string) []Identifier {
	var ids []Identifier
	for _, pos := range []int{65, 1} {
		if collectionV5Matches(term, pos) {
			ids = append(ids, collectionV5ID(pos))
		}
	}
	for pos := range collectionV5Documents {
		if pos != 1 && pos != 2 && pos != 65 && pos != 66 && collectionV5Matches(term, pos) {
			ids = append(ids, collectionV5ID(pos))
		}
	}
	return ids
}

func collectionV5Search(t *testing.T, reader *CollectionReader) []VectorHit {
	t.Helper()
	request := NewVectorSearchRequest(collectionVectorField, []float32{0, 1}).SetK(collectionV5Documents)
	hits, err := reader.SearchVectorRequest(context.Background(), deltaTestSpace, request)
	deltaCheck(t, err)
	assertVectorIDs(t, hits, collectionV5Expected("")...)
	return hits
}

func collectionV5CheckFilters(t *testing.T, reader *CollectionReader) {
	t.Helper()
	for _, test := range []struct {
		term string
		mode collectionFilterMode
	}{
		{collectionV5Broad, collectionFilterExcluded},
		{collectionV5Sparse, collectionFilterAllowed},
	} {
		t.Run(test.term, func(t *testing.T) {
			filter := NewTermQuery(test.term).SetField(collectionV5Group)
			prepared, plan := collectionEnginePrepared(t, reader, filter)
			if len(plan.parts) != len(reader.spaces[deltaTestSpace].active().Parts) || len(plan.deltaIDs) != 2 {
				t.Fatalf("incomplete prepared plan: %+v", plan)
			}
			for pos, part := range plan.parts {
				if part.mode != test.mode {
					t.Fatalf("part %d filter mode = %v, want %v", pos, part.mode, test.mode)
				}
			}
			collectionV5CheckFilteredHits(t, reader, filter, prepared, collectionV5Expected(test.term))
		})
	}
}

func collectionV5CheckFilteredHits(t *testing.T, reader *CollectionReader, filter Query,
	prepared *PreparedVectorFilter, want []Identifier) {
	t.Helper()
	ctx := context.Background()
	query := []float32{0, 1}
	vector := NewVectorSearchRequest(collectionVectorField, query).SetK(collectionV5Documents)
	direct, err := reader.SearchVectorRequest(ctx, deltaTestSpace, vector.SetFilter(filter))
	deltaCheck(t, err)
	hits, err := reader.VectorSearchPrepared(ctx, deltaTestSpace, collectionVectorField, query, collectionV5Documents, prepared)
	deltaCheck(t, err)
	assertVectorIDs(t, hits, want...)
	if !slices.Equal(hits, direct) {
		t.Fatalf("prepared hits differ from direct hits: %v vs %v", hits, direct)
	}
	text := NewTermQuery(collectionV5Text).SetField("body")
	request := NewHybridSearchRequest(text, vector.SetFilter(nil)).SetFilter(filter).
		SetK(collectionV5Documents).SetTextCandidates(collectionV5Documents).SetVectorCandidates(collectionV5Documents)
	hybrid, err := reader.HybridSearch(ctx, deltaTestSpace, request)
	deltaCheck(t, err)
	if len(hybrid) != len(want) {
		t.Fatalf("hybrid returned %d hits, want %d", len(hybrid), len(want))
	}
	for _, hit := range hybrid {
		if hit.TextRank <= 0 || hit.VectorRank <= 0 || hit.VectorRank > len(want) || hit.ID != want[hit.VectorRank-1] {
			t.Fatalf("unexpected hybrid hit: %+v", hit)
		}
	}
}

func collectionV5CheckCold(t *testing.T, config CollectionConfig, probe *collectionEngineStoredProbe,
	current collectionGenerationState, want []VectorHit) {
	t.Helper()
	reader, err := OpenCollectionReader(config, deltaTestSpace)
	deltaCheck(t, err)
	defer func() { deltaCheck(t, reader.Close()) }()
	active := reader.spaces[deltaTestSpace].active()
	epoch := reader.text.reader.Epoch()
	if active.ID != current.ID || active.SyncedTextEpoch == 0 || active.SyncedTextEpoch != epoch {
		t.Fatalf("cold open: generation=%d want=%d synced=%d text=%d", active.ID, current.ID, active.SyncedTextEpoch, epoch)
	}
	probe.visits.Store(0)
	collectionEngineStatus(t, reader, collectionV5Documents-2, collectionV5Documents-2, 0, 0)
	if got := collectionV5Search(t, reader); !slices.Equal(got, want) {
		t.Fatalf("cold hits differ from pre-compaction hits: %v vs %v", got, want)
	}
	if visits := probe.visits.Load(); visits != 0 {
		t.Fatalf("synced cold open visited %d stored documents", visits)
	}
}

func collectionV5CheckGC(t *testing.T, config CollectionConfig, current collectionGenerationState) {
	t.Helper()
	ctx := context.Background()
	maintenance, err := MaintainCollection(ctx, config, deltaTestSpace)
	deltaCheck(t, err)
	if maintenance.RemovedGenerations != 1 || maintenance.PinnedGenerations != 0 || maintenance.RemovedFiles < 4 {
		t.Fatalf("old generation was not fully reclaimed: %+v", maintenance)
	}
	dir := collectionSpacePath(config.Path, deltaTestSpace)
	entries, err := os.ReadDir(dir)
	deltaCheck(t, err)
	want := []string{"spec.json", filepath.Base(collectionLeasePath(dir, current.ID))}
	for _, part := range current.Parts {
		want = append(want, filepath.Base(collectionPartVecPath(dir, part.ID)), filepath.Base(collectionPartMetaPath(dir, part.ID)))
	}
	slices.Sort(want)
	var got []string
	for _, entry := range entries {
		got = append(got, entry.Name())
	}
	if !slices.Equal(got, want) {
		t.Fatalf("files after maintenance = %v, want %v", got, want)
	}
	deltaCheck(t, VerifyCollection(ctx, config, deltaTestSpace))
}

func TestCollectionV5ReaderZeroHeapMetadata(t *testing.T) {
	config := DefaultCollectionConfig(t.TempDir())
	config.VectorStorage = vectorBackendFlatName
	config.DeltaMaxRecords = collectionV5HeapDocuments
	collectionV5BuildHeapCorpus(t, config)

	reader, err := OpenCollectionReader(config, deltaTestSpace)
	deltaCheck(t, err)
	defer func() { deltaCheck(t, reader.Close()) }()
	if len(reader.metas) != 0 || len(reader.views) != 0 {
		t.Fatal("reader eagerly loaded vector metadata or payload before the heap baseline")
	}
	before := collectionV5LiveHeap(reader)
	collectionEngineStatus(t, reader, collectionV5HeapDocuments, collectionV5HeapDocuments, 0, 0)
	ctx := context.Background()
	request := NewVectorSearchRequest(collectionVectorField, []float32{1, 0}).SetK(1)
	hits, err := reader.SearchVectorRequest(ctx, deltaTestSpace, request)
	deltaCheck(t, err)
	if len(hits) != 1 {
		t.Fatalf("expected one vector hit, got %v", hits)
	}
	pending, err := reader.PendingVectors(ctx, deltaTestSpace, "", 32)
	deltaCheck(t, err)
	if len(pending) != 0 {
		t.Fatalf("fully embedded corpus has pending vectors: %v", pending)
	}
	after := collectionV5LiveHeap(reader)
	if after > before && after-before >= 1<<20 {
		t.Fatalf("reader retained %d additional Go heap bytes (before=%d after=%d), want < 1 MiB", after-before, before, after)
	}
}

func collectionV5BuildHeapCorpus(t *testing.T, config CollectionConfig) {
	t.Helper()
	writer := deltaOpenWriter(t, config)
	deltaCheck(t, writer.CreateVectorSpace(VectorSpaceSpec{ID: deltaTestSpace, Storage: vectorBackendFlatName, Dims: 2}))
	docs := make([]*Document, collectionV5HeapDocuments)
	versions := make([]string, collectionV5HeapDocuments)
	padding := strings.Repeat("x", 96)
	for pos := range docs {
		docs[pos] = collectionTestDoc(fmt.Sprintf("heap-%s-%04d", padding, pos), collectionV5Text)
		versions[pos] = fmt.Sprintf("input-%s-%04d", padding, pos)
	}
	revisions, err := writer.UpsertDocuments(docs, versions...)
	deltaCheck(t, err)
	records := make([]VectorRecord, len(revisions))
	for pos, revision := range revisions {
		records[pos] = VectorRecord{ID: revision.ID, Revision: revision.Revision, Vector: []float32{1, 0}}
	}
	deltaCheck(t, writer.UpsertVectors(deltaTestSpace, records))
	deltaCheck(t, writer.CompactVectors(deltaTestSpace))
	parts := deltaCheckState(t, writer, 2, 0).Parts
	collectionV5CheckParts(t, parts, vectorBackendFlatName, collectionV5HeapDocuments)
	deltaCheck(t, writer.Close())
}

func collectionV5LiveHeap(reader *CollectionReader) uint64 {
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	runtime.KeepAlive(reader)
	return stats.HeapAlloc
}
