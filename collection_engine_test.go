package bluge

import (
	"context"
	"fmt"
	"math"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fy0/bluge/index/mergeplan"
)

type collectionEngineStoredProbe struct {
	Field
	visits atomic.Int64
}

func (p *collectionEngineStoredProbe) Value() []byte {
	p.visits.Add(1)
	return p.Field.Value()
}

func collectionEngineAddDocs(t *testing.T, c *Collection, ids ...Identifier) {
	t.Helper()
	docs := make([]*Document, len(ids))
	revisions := make([]string, len(ids))
	for pos, id := range ids {
		docs[pos], revisions[pos] = collectionTestDoc(string(id), "match"), "1"
	}
	_, err := c.UpsertDocuments(docs, revisions...)
	deltaCheck(t, err)
}

func collectionEngineWrite(t *testing.T, c *Collection, ids ...Identifier) {
	t.Helper()
	records := make([]VectorRecord, 0, len(ids))
	for _, id := range ids {
		records = append(records, deltaVector(id, 1, 0))
	}
	deltaCheck(t, c.UpsertVectors(deltaTestSpace, records))
}

func collectionEngineStatus(t *testing.T, r *CollectionReader, docs, valid, pending, stale int) {
	t.Helper()
	status, err := r.VectorStatus(context.Background(), deltaTestSpace)
	deltaCheck(t, err)
	if status.Documents != docs || status.ValidVectors != valid || status.PendingVectors != pending || status.StaleVectors != stale {
		t.Fatalf("status = %+v, want documents=%d valid=%d pending=%d stale=%d", status, docs, valid, pending, stale)
	}
}

func collectionEngineWaitForDiskEpoch(t *testing.T, c *Collection) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		writer, err := c.writer.Reader()
		deltaCheck(t, err)
		disk, err := OpenReader(c.config.TextConfig)
		writerEpoch := writer.reader.Epoch()
		deltaCheck(t, writer.Close())
		deltaCheck(t, err)
		diskEpoch := disk.reader.Epoch()
		deltaCheck(t, disk.Close())
		if writerEpoch == diskEpoch {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("writer epoch %d did not settle on disk (latest %d)", writerEpoch, diskEpoch)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestCollectionEngineSyncedEpoch(t *testing.T) {
	cfg := DefaultCollectionConfig(t.TempDir())
	cfg.VectorStorage = vectorBackendFlatName
	probe := &collectionEngineStoredProbe{Field: NewStoredOnlyField("scan_probe", nil)}
	cfg.TextConfig = cfg.TextConfig.WithVirtualField(probe)
	cfg.TextConfig.indexConfig.MergePlanOptions.CalcBudget = func(int64, int64, *mergeplan.Options) int { return math.MaxInt }
	c := deltaOpenWriter(t, cfg)
	deltaCheck(t, c.CreateVectorSpace(VectorSpaceSpec{ID: deltaTestSpace, Dims: 2}))
	collectionEngineAddDocs(t, c, "a", "b", "c", "d")
	collectionEngineWrite(t, c, "a", "b")
	_, err := c.UpsertDocuments([]*Document{collectionTestDoc("d", "changed")}, "2")
	deltaCheck(t, err)
	probe.visits.Store(0)
	deltaOnly := deltaRead(t, c)
	collectionEngineStatus(t, deltaOnly, 4, 2, 2, 0)
	if visits := probe.visits.Load(); visits != 2 {
		t.Fatalf("delta-only fallback visited %d stored documents, want 2 point lookups", visits)
	}
	deltaCheck(t, deltaOnly.Close())
	collectionEngineWaitForDiskEpoch(t, c)
	deltaCheck(t, c.CompactVectors())
	base := deltaCheckState(t, c, 2, 0)
	probe.visits.Store(0)
	withoutDelta, err := OpenCollectionReader(cfg, deltaTestSpace)
	deltaCheck(t, err)
	t.Cleanup(func() { deltaCheck(t, withoutDelta.Close()) })
	collectionEngineStatus(t, withoutDelta, 4, 2, 2, 0)
	deltaSearch(t, withoutDelta, deltaTestSpace, "a", "b")
	if visits := probe.visits.Load(); visits != 0 {
		t.Fatalf("synced base visited %d stored documents (synced=%d opened=%d)",
			visits, base.SyncedTextEpoch, withoutDelta.text.reader.Epoch())
	}
	deltaCheck(t, c.UpsertVectors(deltaTestSpace, []VectorRecord{deltaVector("a", -1, 0), deltaVector("c", 0, 1)}))
	withDelta := deltaCheckState(t, c, base.ID, 2)
	probe.visits.Store(0)
	cold, err := OpenCollectionReader(cfg, deltaTestSpace)
	deltaCheck(t, err)
	t.Cleanup(func() { deltaCheck(t, cold.Close()) })
	if epoch := cold.text.reader.Epoch(); withDelta.SyncedTextEpoch == 0 || withDelta.SyncedTextEpoch != epoch {
		t.Fatalf("synced epoch = %d, opened text epoch = %d", withDelta.SyncedTextEpoch, epoch)
	}
	collectionEngineStatus(t, cold, 4, 3, 1, 0)
	deltaSearch(t, cold, deltaTestSpace, "b", "c", "a")
	if visits := probe.visits.Load(); visits != 0 {
		t.Fatalf("synced base with delta visited %d stored documents", visits)
	}
	_, err = c.UpsertDocuments([]*Document{collectionTestDoc("a", "changed")}, "2")
	deltaCheck(t, err)
	deltaCheck(t, c.DeleteDocuments("b"))
	fallback := deltaRead(t, c)
	probe.visits.Store(0)
	collectionEngineStatus(t, fallback, 3, 1, 2, 2)
	if visits := probe.visits.Load(); visits != 3 {
		t.Fatalf("fallback visited %d stored documents, want one visit per live document", visits)
	}
	deltaSearch(t, fallback, deltaTestSpace, "c")
	deltaSearch(t, cold, deltaTestSpace, "b", "c", "a")
}

const collectionEngineGroup = "engine_group"

func collectionEngineFilterDocs(t *testing.T, c *Collection) []VectorRecord {
	t.Helper()
	docs, revisions := make([]*Document, 21), make([]string, 21)
	records := make([]VectorRecord, len(docs))
	for pos := range docs {
		id := fmt.Sprintf("v%02d", pos)
		doc := collectionTestDoc(id, "match")
		if pos < 15 || pos == 20 {
			doc.AddField(NewKeywordField(collectionEngineGroup, "most"))
		}
		if pos == 1 || pos == 4 || pos == 7 || pos == 10 {
			doc.AddField(NewKeywordField(collectionEngineGroup, "some"))
		}
		docs[pos], revisions[pos] = doc, "1"
		records[pos] = deltaVector(Identifier(id), float32(pos%5), 0)
	}
	_, err := c.UpsertDocuments(docs, revisions...)
	deltaCheck(t, err)
	return records
}

func collectionEnginePrepared(t *testing.T, r *CollectionReader, filter Query) (*PreparedVectorFilter, collectionPreparedFilter) {
	t.Helper()
	prepared, err := r.PrepareVectorFilter(context.Background(), deltaTestSpace, filter)
	deltaCheck(t, err)
	t.Cleanup(func() { deltaCheck(t, prepared.Close()) })
	plan, ok := prepared.prepared.(collectionPreparedFilter)
	if !ok || prepared.allowedIDs != nil || prepared.docs != nil {
		t.Fatalf("filter did not freeze a Collection plan: %T", prepared.prepared)
	}
	return prepared, plan
}

func TestCollectionEnginePreparedFilters(t *testing.T) {
	deltaForBackends(t, func(t *testing.T, cfg CollectionConfig) {
		cfg.DeltaMaxRecords = 2
		c := deltaOpenWriter(t, cfg)
		deltaCheck(t, c.CreateVectorSpace(VectorSpaceSpec{ID: deltaTestSpace, Dims: 2, Similarity: VectorDot}))
		records := collectionEngineFilterDocs(t, c)
		deltaCheck(t, c.UpsertVectors(deltaTestSpace, records[:20]))
		reader := deltaRead(t, c)
		most := NewTermQuery("most").SetField(collectionEngineGroup)
		for _, tc := range []struct {
			name string
			q    Query
			mode collectionFilterMode
			keys []uint64
		}{
			{"0%", NewMatchNoneQuery(), collectionFilterEmpty, nil},
			{"20%", NewTermQuery("some").SetField(collectionEngineGroup), collectionFilterAllowed, []uint64{2, 5, 8, 11}},
			{"75%", most, collectionFilterExcluded, []uint64{16, 17, 18, 19, 20}},
			{"100%", NewMatchAllQuery(), collectionFilterAll, nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				prepared, plan := collectionEnginePrepared(t, reader, tc.q)
				if len(plan.parts) != 1 || plan.parts[0].mode != tc.mode || !slices.Equal(plan.parts[0].keys, tc.keys) || plan.deltaIDs != nil {
					t.Fatalf("unexpected plan: %+v", plan)
				}
				collectionEngineMatchPrepared(t, reader, tc.q, prepared)
			})
		}
		updated := deltaVector(records[3].ID, 10, 0)
		deltaCheck(t, c.UpsertVectors(deltaTestSpace, []VectorRecord{updated, records[20]}))
		reader = deltaRead(t, c)
		prepared, plan := collectionEnginePrepared(t, reader, most)
		if len(plan.parts) != 1 || plan.parts[0].mode != collectionFilterExcluded ||
			!slices.Equal(plan.parts[0].keys, []uint64{4, 16, 17, 18, 19, 20}) || len(plan.deltaIDs) != 2 {
			t.Fatalf("unexpected preset for stale key and live delta: %+v", plan)
		}
		collectionEngineMatchPrepared(t, reader, most, prepared)
	})
}

func collectionEngineMatchPrepared(t *testing.T, r *CollectionReader, filter Query, prepared *PreparedVectorFilter) {
	t.Helper()
	ctx := context.Background()
	query := []float32{1, 0}
	for _, k := range []int{1, 3, 25} {
		want, err := r.SearchVectorRequest(ctx, deltaTestSpace, NewVectorSearchRequest(collectionVectorField, query).SetK(k).SetFilter(filter))
		deltaCheck(t, err)
		got, err := r.VectorSearchPrepared(ctx, deltaTestSpace, collectionVectorField, query, k, prepared)
		deltaCheck(t, err)
		if !slices.Equal(got, want) {
			t.Fatalf("prepared k=%d: %v, want %v", k, got, want)
		}
	}
}

func TestCollectionEngineConcurrentQueries(t *testing.T) {
	previous := runtime.GOMAXPROCS(max(2, runtime.GOMAXPROCS(0)))
	defer runtime.GOMAXPROCS(previous)
	deltaForBackends(t, func(t *testing.T, cfg CollectionConfig) {
		cfg.DeltaMaxRecords = 1
		c := deltaOpenWriter(t, cfg)
		spec := VectorSpaceSpec{ID: deltaTestSpace, Dims: 2, Similarity: VectorDot, SegmentMaxVectors: 4}
		if cfg.VectorStorage == vectorBackendUSearchName {
			spec.FlatThreshold = 3
		}
		deltaCheck(t, c.CreateVectorSpace(spec))
		collectionEngineAddDocs(t, c, "a", "b", "c", "d", "e", "f", "g", "h")
		collectionEngineWrite(t, c, "a", "b", "c", "d", "e", "f")
		deltaCheck(t, c.UpsertVectors(spec.ID, []VectorRecord{deltaVector("a", 0, 0), deltaVector("g", 1, 0), deltaVector("h", 2, 0)}))
		deltaCheck(t, c.UpsertVectors(spec.ID, []VectorRecord{deltaVector("f", 2, 0)}))
		g := c.spaces[spec.ID].active()
		if len(g.Parts) != 3 || g.Parts[0].Format != cfg.VectorStorage || g.Parts[1].Format != vectorBackendFlatName || g.SyncedTextEpoch != 0 {
			t.Fatalf("missing cross-part overwrite or mixed parts: %+v", g)
		}
		r := deltaRead(t, c)
		filter := NewTermQuery("match").SetField("body")
		prepared, _ := collectionEnginePrepared(t, r, filter)
		want := []VectorHit{{ID: "f", Score: 2}, {ID: "h", Score: 2}, {ID: "b", Score: 1}, {ID: "c", Score: 1},
			{ID: "d", Score: 1}, {ID: "e", Score: 1}, {ID: "g", Score: 1}, {ID: "a", Score: 0}}
		collectionEngineConcurrentSearch(t, r, prepared, want)
	})
}

func collectionEngineConcurrentSearch(t *testing.T, r *CollectionReader, prepared *PreparedVectorFilter, want []VectorHit) {
	t.Helper()
	ctx := context.Background()
	query := []float32{1, 0}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, k := range []int{3, len(want), 4, 1, 3, len(want)} {
				plain, err := r.SearchVectorRequest(ctx, deltaTestSpace, NewVectorSearchRequest(collectionVectorField, query).SetK(k))
				if err != nil || !slices.Equal(plain, want[:k]) {
					t.Errorf("plain k=%d: %v, %v; want %v", k, plain, err, want[:k])
					return
				}
				got, err := r.VectorSearchPrepared(ctx, deltaTestSpace, collectionVectorField, query, k, prepared)
				if err != nil || !slices.Equal(got, want[:k]) {
					t.Errorf("prepared k=%d: %v, %v; want %v", k, got, err, want[:k])
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestCollectionEngineStreamAndCompact(t *testing.T) {
	cfg := DefaultCollectionConfig(t.TempDir())
	cfg.VectorStorage, cfg.DeltaMaxRecords = vectorBackendFlatName, 1
	probe := &collectionEngineStoredProbe{Field: NewStoredOnlyField("scan_probe", nil)}
	cfg.TextConfig = cfg.TextConfig.WithVirtualField(probe)
	cfg.TextConfig.indexConfig.MergePlanOptions.CalcBudget = func(int64, int64, *mergeplan.Options) int { return math.MaxInt }
	c := deltaOpenWriter(t, cfg)
	deltaCheck(t, c.CreateVectorSpace(VectorSpaceSpec{ID: deltaTestSpace, Dims: 2, SegmentMaxVectors: 4}))
	collectionEngineAddDocs(t, c, "a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l", "m", "n", "o")
	collectionEngineWaitForDiskEpoch(t, c)
	collectionEngineWrite(t, c, "a", "b", "c", "d", "e", "f")
	base := deltaCheckState(t, c, 1, 0)
	collectionEnginePartCounts(t, base, 4, 2)
	collectionEngineWrite(t, c, "g", "h")
	filled := deltaCheckState(t, c, 2, 0)
	collectionEnginePartCounts(t, filled, 4, 4)
	if filled.Parts[0] != base.Parts[0] || filled.Parts[1] == base.Parts[1] || filled.SyncedTextEpoch != base.SyncedTextEpoch {
		t.Fatalf("tail fill rewrote a full part or lost synchronization: %+v", filled)
	}
	probe.visits.Store(0)
	deltaCheck(t, c.UpsertVectors(deltaTestSpace, []VectorRecord{deltaVector("a", -1, 0), deltaVector("i", 1, 0)}))
	overlap := deltaCheckState(t, c, 3, 0)
	collectionEnginePartCounts(t, overlap, 4, 4, 2)
	if visits := probe.visits.Load(); visits != 2 {
		t.Fatalf("streaming overflow visited %d stored documents, want 2 input validations", visits)
	}
	if !slices.Equal(overlap.Parts[:2], filled.Parts) || overlap.SyncedTextEpoch != 0 {
		t.Fatalf("cross-part overwrite lost shared parts or kept a synced epoch: %+v", overlap)
	}
	collectionEngineWrite(t, c, "j", "k", "l", "m", "n")
	sealed := deltaCheckState(t, c, 4, 0)
	collectionEnginePartCounts(t, sealed, 4, 4, 2, 4, 1)
	if !slices.Equal(sealed.Parts[:3], overlap.Parts) {
		t.Fatalf("oversize tail merge rewrote a part: %+v", sealed)
	}
	r := deltaRead(t, c)
	collectionEngineStatus(t, r, 15, 14, 1, 0)
	deltaSearch(t, r, deltaTestSpace, "b", "c", "d")
	deltaCheck(t, r.Close())
	deltaCheck(t, c.DeleteDocuments("e", "f", "g", "j", "k", "l"))
	collectionEngineWrite(t, c, "o")
	deltaCheck(t, c.CompactVectors())
	compacted := deltaCheckState(t, c, 5, 0)
	collectionEnginePartCounts(t, compacted, 2, 3, 4)
	if compacted.Parts[0] != overlap.Parts[2] || compacted.Parts[1].ID <= sealed.Parts[4].ID || compacted.SyncedTextEpoch == 0 {
		t.Fatalf("compaction did not preserve only the clean block: %+v", compacted)
	}
	collectionEngineStatus(t, deltaRead(t, c), 9, 9, 0, 0)
	deltaCheck(t, c.CompactVectors())
	if again := deltaCheckState(t, c, compacted.ID, 0); !slices.Equal(again.Parts, compacted.Parts) {
		t.Fatalf("second compaction rewrote parts: %+v", again)
	}
}

func collectionEnginePartCounts(t *testing.T, g collectionGenerationState, counts ...uint32) {
	t.Helper()
	got := make([]uint32, len(g.Parts))
	for pos, part := range g.Parts {
		got[pos] = part.Count
	}
	if !slices.Equal(got, counts) {
		t.Fatalf("generation %d has part counts %v, want %v", g.ID, got, counts)
	}
}

func TestCollectionEngineCompactCleanFragments(t *testing.T) {
	cfg := DefaultCollectionConfig(t.TempDir())
	cfg.VectorStorage, cfg.DeltaMaxRecords = vectorBackendFlatName, 1
	c := deltaOpenWriter(t, cfg)
	deltaCheck(t, c.CreateVectorSpace(VectorSpaceSpec{ID: deltaTestSpace, Dims: 2, SegmentMaxVectors: 4}))
	collectionEngineAddDocs(t, c, "a", "b", "c", "d", "e", "f", "g", "h", "i", "j")
	collectionEngineWrite(t, c, "a", "b", "c", "d", "e")
	collectionEngineWrite(t, c, "f", "g", "h", "i", "j")
	base := deltaCheckState(t, c, 2, 0)
	collectionEnginePartCounts(t, base, 4, 1, 4, 1)
	deltaCheck(t, c.CompactVectors())
	compacted := deltaCheckState(t, c, 3, 0)
	collectionEnginePartCounts(t, compacted, 4, 4, 2)
	if compacted.Parts[0] != base.Parts[0] || compacted.Parts[1] != base.Parts[2] {
		t.Fatalf("fragment merge rewrote a clean full block: %+v", compacted)
	}
	deltaCheck(t, c.CompactVectors())
	deltaCheckState(t, c, 3, 0)
}

func TestCollectionEngineStreamKeepsStaleDeltaAuthority(t *testing.T) {
	cfg := DefaultCollectionConfig(t.TempDir())
	cfg.VectorStorage, cfg.DeltaMaxRecords = vectorBackendFlatName, 1
	c := deltaOpenWriter(t, cfg)
	deltaCheck(t, c.CreateVectorSpace(VectorSpaceSpec{ID: deltaTestSpace, Dims: 2, SegmentMaxVectors: 2}))
	collectionEngineAddDocs(t, c, "a", "b", "c")
	collectionEngineWrite(t, c, "a", "b")
	base := deltaCheckState(t, c, 1, 0)
	_, err := c.UpsertDocuments([]*Document{collectionTestDoc("a", "changed")}, "2")
	deltaCheck(t, err)
	updated := deltaVector("a", -1, 0)
	updated.Revision = "2"
	deltaCheck(t, c.UpsertVectors(deltaTestSpace, []VectorRecord{updated}))
	collectionEngineAddDocs(t, c, "a")
	collectionEngineWrite(t, c, "c")
	flushed := deltaCheckState(t, c, 2, 1)
	if flushed.Parts[0] != base.Parts[0] || flushed.SyncedTextEpoch != 0 {
		t.Fatalf("stale delta must shadow the retained base: %+v", flushed)
	}
	r := deltaRead(t, c)
	collectionEngineStatus(t, r, 3, 2, 1, 1)
	deltaSearch(t, r, deltaTestSpace, "b", "c")
	deltaCheck(t, c.CompactVectors())
	deltaCheckState(t, c, 3, 0)
	deltaSearch(t, deltaRead(t, c), deltaTestSpace, "b", "c")
}

func TestCollectionEngineStreamDoesNotTrustOldTail(t *testing.T) {
	cfg := DefaultCollectionConfig(t.TempDir())
	cfg.VectorStorage, cfg.DeltaMaxRecords = vectorBackendFlatName, 1
	c := deltaOpenWriter(t, cfg)
	deltaCheck(t, c.CreateVectorSpace(VectorSpaceSpec{ID: deltaTestSpace, Dims: 2, SegmentMaxVectors: 4}))
	collectionEngineAddDocs(t, c, "a", "b", "c", "d")
	collectionEngineWrite(t, c, "a", "b")
	deltaCheck(t, c.DeleteDocuments("a"))
	collectionEngineWrite(t, c, "c", "d")
	filled := deltaCheckState(t, c, 2, 0)
	collectionEnginePartCounts(t, filled, 4)
	if filled.SyncedTextEpoch != 0 {
		t.Fatalf("rewritten tail contained unverified old rows: %+v", filled)
	}
	r := deltaRead(t, c)
	collectionEngineStatus(t, r, 3, 3, 0, 1)
	deltaSearch(t, r, deltaTestSpace, "b", "c", "d")
}

func TestCollectionEngineNativeTailPromotion(t *testing.T) {
	cfg := DefaultCollectionConfig(t.TempDir())
	cfg.LibraryPath, cfg.DeltaMaxRecords = deltaLibrary(t), 2
	c := deltaOpenWriter(t, cfg)
	spec := VectorSpaceSpec{ID: deltaTestSpace, Dims: 2, SegmentMaxVectors: 4, FlatThreshold: 3}
	deltaCheck(t, c.CreateVectorSpace(spec))
	collectionEngineAddDocs(t, c, "a", "b", "c", "d", "e", "f", "g", "h")
	collectionEngineWrite(t, c, "a", "b", "c", "d", "e")
	base := deltaCheckState(t, c, 1, 0)
	if base.Parts[1].Format != vectorBackendFlatName {
		t.Fatalf("initial tail should be flat: %+v", base)
	}
	collectionEngineWrite(t, c, "f", "g", "h")
	promoted := deltaCheckState(t, c, 2, 0)
	collectionEnginePartCounts(t, promoted, 4, 4)
	if promoted.Parts[0] != base.Parts[0] || promoted.Parts[1].Format != vectorBackendUSearchName {
		t.Fatalf("tail was not promoted in isolation: %+v", promoted)
	}
	deltaSearch(t, deltaRead(t, c), deltaTestSpace, "a", "b", "c")
}

func collectionEngineNativeRows(t *testing.T, c *Collection, count int) []VectorRecord {
	t.Helper()
	ids, records := make([]Identifier, count), make([]VectorRecord, count)
	for pos := range ids {
		ids[pos] = Identifier(fmt.Sprintf("v%03d", pos))
		records[pos] = deltaVector(ids[pos], float32(pos), -float32(pos)/2)
	}
	collectionEngineAddDocs(t, c, ids...)
	return records
}

func TestCollectionEngineNativeIncrementalAndRebuild(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		change                int
		overflow              bool
		connectivity          int
		quantization          VectorQuantization
		wantFirstKeyRecipient int
	}{
		{name: "incremental compact", change: 40, wantFirstKeyRecipient: 362},
		{name: "incremental overflow", change: 40, overflow: true, wantFirstKeyRecipient: 362},
		{name: "high delete rate", change: 120, wantFirstKeyRecipient: 118},
		{name: "connectivity mismatch", change: 40, connectivity: 24, wantFirstKeyRecipient: 38},
		{name: "quantization mismatch", change: 40, quantization: VectorQuantizationF16, wantFirstKeyRecipient: 38},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultCollectionConfig(t.TempDir())
			cfg.LibraryPath, cfg.DeltaMaxRecords = deltaLibrary(t), 2
			if tc.overflow {
				cfg.DeltaMaxRecords = 1
			}
			c := deltaOpenWriter(t, cfg)
			deltaCheck(t, c.CreateVectorSpace(VectorSpaceSpec{ID: deltaTestSpace, Dims: 2, Similarity: VectorDot}))
			records := collectionEngineNativeRows(t, c, 400)
			deltaCheck(t, c.UpsertVectors(deltaTestSpace, records))
			base := deltaCheckState(t, c, 1, 0)
			live := collectionEngineNativeChanges(t, c, records, tc.change)
			updates := live[:2]
			if tc.connectivity != 0 {
				c.config.USearchOptions.Connectivity = tc.connectivity
			}
			deltaCheck(t, c.UpsertVectors(deltaTestSpace, updates))
			space := c.spaces[deltaTestSpace]
			g := space.active()
			if tc.quantization != "" {
				space.Quantization = tc.quantization
				text, err := c.writer.Reader()
				deltaCheck(t, err)
				g, _, err = c.buildCollectionGeneration(text, space, nil)
				deltaCheck(t, text.Close())
				deltaCheck(t, err)
			} else if !tc.overflow {
				deltaCheck(t, c.CompactVectors())
				g = deltaCheckState(t, c, 2, 0)
			}
			collectionEnginePartCounts(t, g, uint32(len(live)))
			if g.ID != 2 || g.Parts[0].ID == base.Parts[0].ID {
				t.Fatalf("native mutation did not publish a new immutable part: %+v", g)
			}
			collectionEngineCheckNativeRows(t, c, space, g.Parts[0], live, records[tc.wantFirstKeyRecipient].ID)
			if tc.quantization == "" {
				deltaCheck(t, c.CompactVectors())
				deltaCheckState(t, c, g.ID, 0)
			}
		})
	}
}

func collectionEngineNativeChanges(t *testing.T, c *Collection, records []VectorRecord, stale int) []VectorRecord {
	t.Helper()
	deleted := make([]Identifier, stale-2)
	for pos := range deleted {
		deleted[pos] = records[pos].ID
	}
	deltaCheck(t, c.DeleteDocuments(deleted...))
	live := append([]VectorRecord(nil), records[len(deleted):]...)
	_, err := c.UpsertDocuments([]*Document{
		collectionTestDoc(string(live[0].ID), "updated"), collectionTestDoc(string(live[1].ID), "updated"),
	}, "2", "2")
	deltaCheck(t, err)
	for pos := range 2 {
		live[pos].Revision = "2"
		live[pos].Vector = []float32{float32(pos) + 500, 7}
	}
	return live
}

func collectionEngineCheckNativeRows(t *testing.T, c *Collection, space collectionSpace, ref collectionPartRef,
	records []VectorRecord, firstID Identifier) {
	t.Helper()
	part, err := openCollectionPart(c.config, space, ref, nil)
	deltaCheck(t, err)
	t.Cleanup(func() { deltaCheck(t, part.Close()) })
	options := c.config.USearchOptions
	options.Quantization = space.Quantization
	if part.handle == nil || !usearchPayloadMatchesOptions(part.vecMM, space.Spec.Dims, space.Spec.Similarity, options) {
		t.Fatalf("native payload does not match effective options: %+v", options)
	}
	id, ok := part.meta.IDBytes(1)
	if !ok || Identifier(id) != firstID {
		t.Fatalf("key 1 belongs to %q, want %q", id, firstID)
	}
	buf := make([]float32, space.Spec.Dims)
	for _, record := range records {
		key, revision, ok := part.meta.Lookup([]byte(record.ID))
		if !ok || string(revision) != record.Revision {
			t.Fatalf("metadata for %q: key %d revision %q", record.ID, key, revision)
		}
		deltaCheck(t, part.readVector(key, buf))
		if !slices.Equal(buf, record.Vector) {
			t.Fatalf("vector for %q: %v, want %v", record.ID, buf, record.Vector)
		}
	}
	deltaCheck(t, part.Close())
}

func TestCollectionEngineNativeTailIncremental(t *testing.T) {
	cfg := DefaultCollectionConfig(t.TempDir())
	cfg.LibraryPath, cfg.DeltaMaxRecords = deltaLibrary(t), 1
	c := deltaOpenWriter(t, cfg)
	deltaCheck(t, c.CreateVectorSpace(VectorSpaceSpec{ID: deltaTestSpace, Dims: 2, SegmentMaxVectors: 512}))
	base := collectionEngineNativeRows(t, c, 300)
	collectionEngineAddDocs(t, c, "a", "b")
	deltaCheck(t, c.UpsertVectors(deltaTestSpace, base))
	additions := []VectorRecord{deltaVector("a", 1, 0), deltaVector("b", 2, 0)}
	deltaCheck(t, c.UpsertVectors(deltaTestSpace, additions))
	g := deltaCheckState(t, c, 2, 0)
	collectionEnginePartCounts(t, g, 302)
	collectionEngineCheckNativeRows(t, c, c.spaces[deltaTestSpace], g.Parts[0], append(base, additions...), base[0].ID)
}
