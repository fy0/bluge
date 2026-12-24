package bluge

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"os"
	"testing"
)

const deltaTestSpace = "model"

func deltaCheck(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func deltaLibrary(t *testing.T) string {
	t.Helper()
	if !usearchNativeSupported {
		t.Skip("native USearch is unavailable in this build")
	}
	library := os.Getenv("BLUGE_USEARCH_LIBRARY_PATH")
	if library == "" {
		t.Skip("set BLUGE_USEARCH_LIBRARY_PATH to run the native Collection cases")
	}
	return library
}

func deltaForBackends(t *testing.T, run func(*testing.T, CollectionConfig)) {
	t.Helper()
	for _, storage := range []string{vectorBackendFlatName, vectorBackendUSearchName} {
		t.Run(storage, func(t *testing.T) {
			cfg := DefaultCollectionConfig(t.TempDir())
			cfg.VectorStorage = storage
			if storage == vectorBackendUSearchName {
				cfg.LibraryPath = deltaLibrary(t)
			}
			run(t, cfg)
		})
	}
}

func deltaOpenWriter(t *testing.T, cfg CollectionConfig) *Collection {
	t.Helper()
	c, err := OpenCollection(cfg)
	deltaCheck(t, err)
	t.Cleanup(func() { deltaCheck(t, c.Close()) })
	return c
}

func deltaSetup(t *testing.T, cfg CollectionConfig) *Collection {
	t.Helper()
	c := deltaOpenWriter(t, cfg)
	deltaCheck(t, c.CreateVectorSpace(VectorSpaceSpec{ID: deltaTestSpace, Dims: 2}))
	_, err := c.UpsertDocuments([]*Document{
		collectionTestDoc("a", "base"), collectionTestDoc("b", "delta"), collectionTestDoc("c", "pending"),
	}, "1", "1", "1")
	deltaCheck(t, err)
	return c
}

func deltaVector(id Identifier, x, y float32) VectorRecord {
	return VectorRecord{ID: id, Revision: "1", Vector: []float32{x, y}}
}

func deltaRead(t *testing.T, c *Collection) *CollectionReader {
	t.Helper()
	r, err := c.Reader(deltaTestSpace)
	deltaCheck(t, err)
	t.Cleanup(func() { deltaCheck(t, r.Close()) })
	return r
}

func deltaSearch(t *testing.T, r *CollectionReader, spaceID string, ids ...Identifier) {
	t.Helper()
	hits, err := r.SearchVectorRequest(context.Background(), spaceID,
		NewVectorSearchRequest(collectionVectorField, []float32{1, 0}).SetK(3))
	deltaCheck(t, err)
	assertVectorIDs(t, hits, ids...)
}

func deltaCheckState(t *testing.T, c *Collection, generation uint64, records int) collectionGenerationState {
	t.Helper()
	s := c.spaces[deltaTestSpace].active()
	if s.ID != generation || s.DeltaRecords != records || (s.DeltaLength == 0) != (records == 0) {
		t.Fatalf("state = gen %d, delta records %d, bytes %d; want gen %d and %d delta records",
			s.ID, s.DeltaRecords, s.DeltaLength, generation, records)
	}
	return s
}

func TestCollectionDeltaVisibilityAndReopen(t *testing.T) {
	deltaForBackends(t, func(t *testing.T, cfg CollectionConfig) {
		ctx := context.Background()
		c := deltaSetup(t, cfg)
		deltaCheck(t, c.UpsertVectors(deltaTestSpace, []VectorRecord{deltaVector("a", 0, 1)}))
		first := deltaCheckState(t, c, 1, 1)
		if first.Parts == nil || len(first.Parts) != 0 || first.SyncedTextEpoch == 0 || c.spaces[deltaTestSpace].NextPartID != 1 {
			t.Fatalf("cold start did not commit a Delta-only generation: %+v", first)
		}
		_, partID, err := collectionDiskIDs(collectionSpacePath(cfg.Path, deltaTestSpace))
		deltaCheck(t, err)
		if partID != 0 {
			t.Fatal("cold start published a part")
		}
		before := deltaRead(t, c)
		pending, err := before.PendingVectors(ctx, deltaTestSpace, "", 1)
		deltaCheck(t, err)
		if len(pending) != 1 || pending[0].ID != "b" {
			t.Fatalf("initial pending: %v", pending)
		}
		deltaCheck(t, before.Close())
		deltaCheck(t, c.UpsertVectors(deltaTestSpace, []VectorRecord{deltaVector("b", 1, 0)}))
		deltaCheckState(t, c, 1, 2)
		latest := deltaRead(t, c)
		deltaCheckVisible(t, latest)
		deltaCheck(t, latest.Close())
		deltaCheck(t, c.Close())
		c = deltaOpenWriter(t, cfg)
		deltaCheckState(t, c, 1, 2)
		latest, err = OpenCollectionReader(cfg, deltaTestSpace)
		deltaCheck(t, err)
		t.Cleanup(func() { deltaCheck(t, latest.Close()) })
		deltaCheckVisible(t, latest)
		deltaCheck(t, latest.Close())
		deltaCheck(t, c.DeleteDocuments("b"))
		deltaCheck(t, c.CompactVectors())
		deltaCheckState(t, c, 2, 0)
		deltaSearch(t, deltaRead(t, c), deltaTestSpace, "a")
	})
}

func deltaCheckVisible(t *testing.T, r *CollectionReader) {
	t.Helper()
	ctx := context.Background()
	deltaSearch(t, r, deltaTestSpace, "b", "a")
	request := NewVectorSearchRequest(collectionVectorField, []float32{1, 0}).SetK(1)
	hits, err := r.SearchVectorRequest(ctx, deltaTestSpace, request)
	deltaCheck(t, err)
	assertVectorIDs(t, hits, "b")
	status, err := r.VectorStatus(ctx, deltaTestSpace)
	deltaCheck(t, err)
	if status.Generation != 1 || status.ValidVectors != 2 || status.PendingVectors != 1 || status.StaleVectors != 0 {
		t.Fatalf("unexpected status: %+v", status)
	}
	pending, err := r.PendingVectors(ctx, deltaTestSpace, "a", 1)
	deltaCheck(t, err)
	if len(pending) != 1 || pending[0] != (DocumentRevision{ID: "c", Revision: "1"}) {
		t.Fatalf("pending: %v", pending)
	}
	query := NewMatchQuery("delta").SetField("body")
	hybrid, err := r.HybridSearch(ctx, deltaTestSpace, NewHybridSearchRequest(query, request).SetK(1))
	deltaCheck(t, err)
	if len(hybrid) != 1 || hybrid[0].ID != "b" || hybrid[0].VectorRank != 1 {
		t.Fatalf("hybrid: %+v", hybrid)
	}
	for _, id := range []Identifier{"a", "b"} {
		term := "base"
		if id == "b" {
			term = "delta"
		}
		filter, err := r.PrepareVectorFilter(ctx, deltaTestSpace, NewMatchQuery(term).SetField("body"))
		deltaCheck(t, err)
		t.Cleanup(func() { deltaCheck(t, filter.Close()) })
		hits, err = r.VectorSearchPrepared(ctx, deltaTestSpace, collectionVectorField, []float32{1, 0}, 2, filter)
		deltaCheck(t, err)
		assertVectorIDs(t, hits, id)
		deltaCheck(t, filter.Close())
	}
}

func TestCollectionDeltaSnapshotIsolation(t *testing.T) {
	deltaForBackends(t, func(t *testing.T, cfg CollectionConfig) {
		ctx := context.Background()
		c := deltaSetup(t, cfg)
		deltaCheck(t, c.UpsertVectors(deltaTestSpace, []VectorRecord{deltaVector("a", 1, 0), deltaVector("b", 0, 1)}))
		deltaCheck(t, c.CompactVectors(deltaTestSpace))
		base := deltaCheckState(t, c, 2, 0)
		r1 := deltaRead(t, c)
		deltaCheck(t, c.UpsertVectors(deltaTestSpace, []VectorRecord{deltaVector("a", -1, 0), deltaVector("c", 1, 0)}))
		first := deltaCheckState(t, c, 2, 2)
		r2, err := OpenCollectionReader(cfg, deltaTestSpace)
		deltaCheck(t, err)
		t.Cleanup(func() { deltaCheck(t, r2.Close()) })
		if r1.spaces[deltaTestSpace].active().DeltaLength != 0 || r2.spaces[deltaTestSpace].active().DeltaLength != first.DeltaLength {
			t.Fatal("readers did not capture independent Delta lengths")
		}
		deltaCheck(t, c.UpsertVectors(deltaTestSpace, []VectorRecord{deltaVector("a", 1, 1)}))
		deltaCheckState(t, c, 2, 3)
		dir := collectionSpacePath(cfg.Path, deltaTestSpace)
		path := collectionDeltaPath(dir, base.ID)
		deltaAppendGarbage(t, path)
		sealed, err := os.ReadFile(path) // #nosec G703
		deltaCheck(t, err)
		deltaCheck(t, c.CompactVectors(deltaTestSpace))
		deltaCheckState(t, c, 3, 0)
		got, err := os.ReadFile(path) // #nosec G703
		deltaCheck(t, err)
		if !bytes.Equal(got, sealed) {
			t.Fatal("compaction modified the pinned Delta file")
		}
		deltaSearch(t, r1, deltaTestSpace, "a", "b")
		deltaSearch(t, r2, deltaTestSpace, "c", "b", "a")
		deltaSearch(t, deltaRead(t, c), deltaTestSpace, "c", "a", "b")
		deltaCheck(t, r1.Close())
		maintenance, err := c.Maintain(ctx)
		deltaCheck(t, err)
		if maintenance.PinnedGenerations != 1 {
			t.Fatalf("remaining reader did not pin the old generation: %+v", maintenance)
		}
		deltaCheck(t, r2.Close())
		maintenance, err = c.Maintain(ctx)
		deltaCheck(t, err)
		if maintenance.RemovedGenerations != 1 || maintenance.RemovedFiles != 4 {
			t.Fatalf("retirement: %+v", maintenance)
		}
		partID := base.Parts[0].ID
		for _, old := range []string{collectionPartVecPath(dir, partID), collectionPartMetaPath(dir, partID), path, collectionLeasePath(dir, base.ID)} {
			if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("old generation file still present: %s: %v", old, err)
			}
		}
	})
}

func TestCollectionDeltaStaleOverrides(t *testing.T) {
	deltaForBackends(t, func(t *testing.T, cfg CollectionConfig) {
		ctx := context.Background()
		c := deltaSetup(t, cfg)
		deltaCheck(t, c.UpsertVectors(deltaTestSpace, []VectorRecord{deltaVector("a", 1, 0), deltaVector("c", 0, 1)}))
		deltaCheck(t, c.CompactVectors(deltaTestSpace))
		_, err := c.UpsertDocuments([]*Document{collectionTestDoc("a", "updated")}, "2")
		deltaCheck(t, err)
		updated := deltaVector("a", -1, 0)
		updated.Revision = "2"
		deltaCheck(t, c.UpsertVectors(deltaTestSpace, []VectorRecord{updated, deltaVector("b", 1, 0)}))
		if deltaCheckState(t, c, 2, 2).SyncedTextEpoch != 0 {
			t.Fatal("appending across text epochs did not invalidate the synced epoch")
		}
		deltaSearch(t, deltaRead(t, c), deltaTestSpace, "b", "c", "a")
		_, err = c.UpsertDocuments([]*Document{collectionTestDoc("a", "reverted")}, "1")
		deltaCheck(t, err)
		deltaCheck(t, c.DeleteDocuments("b"))
		r := deltaRead(t, c)
		deltaSearch(t, r, deltaTestSpace, "c")
		status, err := r.VectorStatus(ctx, deltaTestSpace)
		deltaCheck(t, err)
		if status.ValidVectors != 1 || status.PendingVectors != 1 || status.StaleVectors != 2 {
			t.Fatalf("Delta should override the matching Base revision: %+v", status)
		}
		pending, err := r.PendingVectors(ctx, deltaTestSpace, "", 2)
		deltaCheck(t, err)
		if len(pending) != 1 || pending[0].ID != "a" {
			t.Fatalf("stale pending: %v", pending)
		}
		deltaCheck(t, c.CompactVectors(deltaTestSpace))
		deltaCheckState(t, c, 3, 0)
		deltaSearch(t, deltaRead(t, c), deltaTestSpace, "c")
	})
}

func deltaAppendGarbage(t *testing.T, path string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0) // #nosec G703
	deltaCheck(t, err)
	_, err = f.Write(bytes.Repeat([]byte{0xff}, 512))
	deltaCheck(t, errors.Join(err, f.Close()))
}

func TestCollectionDeltaCrashTailAndCorruption(t *testing.T) {
	deltaForBackends(t, func(t *testing.T, cfg CollectionConfig) {
		ctx := context.Background()
		c := deltaSetup(t, cfg)
		deltaCheck(t, c.UpsertVectors(deltaTestSpace, []VectorRecord{deltaVector("a", 0, 1)}))
		deltaCheck(t, c.UpsertVectors(deltaTestSpace, []VectorRecord{deltaVector("b", 1, 0)}))
		path := collectionDeltaPath(collectionSpacePath(cfg.Path, deltaTestSpace), 1)
		prefix, err := os.ReadFile(path) // #nosec G703
		deltaCheck(t, err)
		old := deltaRead(t, c)
		deltaAppendGarbage(t, path)
		deltaCheck(t, VerifyCollection(ctx, cfg))
		deltaSearch(t, deltaRead(t, c), deltaTestSpace, "b", "a")
		deltaCheck(t, c.UpsertVectors(deltaTestSpace, []VectorRecord{deltaVector("c", -1, 0)}))
		current := deltaCheckState(t, c, 1, 3)
		data, err := os.ReadFile(path) // #nosec G703
		deltaCheck(t, err)
		if int64(len(data)) != current.DeltaLength || !bytes.HasPrefix(data, prefix) {
			t.Fatal("append did not preserve the prefix and remove the crash tail")
		}
		deltaSearch(t, old, deltaTestSpace, "b", "a")
		deltaSearch(t, deltaRead(t, c), deltaTestSpace, "b", "a", "c")
		deltaCheck(t, VerifyCollection(ctx, cfg))
		data[len(data)-1] ^= 1
		deltaCheck(t, os.WriteFile(path, data, 0o600)) // #nosec G703
		if err := VerifyCollection(ctx, cfg); !errors.Is(err, ErrCollectionCorrupt) {
			t.Fatalf("VerifyCollection accepted a modified frame: %v", err)
		}
		r, err := OpenCollectionReader(cfg, deltaTestSpace)
		deltaCheck(t, err)
		t.Cleanup(func() { deltaCheck(t, r.Close()) })
		if _, err := r.PendingVectors(ctx, deltaTestSpace, "", 1); !errors.Is(err, ErrCollectionCorrupt) {
			t.Fatalf("reader accepted a modified frame: %v", err)
		}
	})
}

func TestCollectionDeltaThresholds(t *testing.T) {
	deltaForBackends(t, func(t *testing.T, cfg CollectionConfig) {
		for _, limit := range []string{"records", "bytes"} {
			t.Run(limit, func(t *testing.T) {
				config := cfg
				config.Path = t.TempDir()
				const oneRecordLength = 8 + 8 + 4 + 12 + 1 + 1 + 8
				if limit == "records" {
					config.DeltaMaxRecords = 1
				} else {
					config.DeltaMaxBytes = oneRecordLength
				}
				c := deltaSetup(t, config)
				deltaCheck(t, c.UpsertVectors(deltaTestSpace, []VectorRecord{deltaVector("a", -1, 0)}))
				if got := deltaCheckState(t, c, 1, 1).DeltaLength; got != oneRecordLength {
					t.Fatalf("one-frame log length = %d, want %d", got, oneRecordLength)
				}
				deltaCheck(t, c.UpsertVectors(deltaTestSpace, []VectorRecord{deltaVector("b", 0, 1)}))
				deltaCheckState(t, c, 2, 0)
				deltaCheck(t, c.UpsertVectors(deltaTestSpace, []VectorRecord{deltaVector("c", 1, 0)}))
				deltaCheckState(t, c, 2, 1)
				deltaSearch(t, deltaRead(t, c), deltaTestSpace, "c", "b", "a")
			})
		}
	})
}

func TestCollectionDeltaCompactEmpty(t *testing.T) {
	deltaForBackends(t, func(t *testing.T, cfg CollectionConfig) {
		c := deltaSetup(t, cfg)
		deltaCheck(t, c.CompactVectors())
		deltaCheckState(t, c, 0, 0)
		deltaCheck(t, c.UpsertVectors(deltaTestSpace, []VectorRecord{deltaVector("a", 0, 1)}))
		deltaCheck(t, c.UpsertVectors(deltaTestSpace, []VectorRecord{deltaVector("b", 1, 0)}))
		deltaCheck(t, c.DeleteDocuments("a", "b", "c"))
		if err := c.CompactVectors(deltaTestSpace, "unknown"); !errors.Is(err, ErrVectorSpaceNotFound) {
			t.Fatalf("unknown space: %v", err)
		}
		deltaCheckState(t, c, 1, 2)
		deltaCheck(t, c.CompactVectors())
		empty := deltaCheckState(t, c, 2, 0)
		if empty.Parts == nil || len(empty.Parts) != 0 {
			t.Fatalf("not an empty base: %+v", empty)
		}
		deltaCheck(t, VerifyCollection(context.Background(), cfg))
		deltaSearch(t, deltaRead(t, c), deltaTestSpace)
		_, err := c.UpsertDocuments([]*Document{collectionTestDoc("a", "restored")}, "1")
		deltaCheck(t, err)
		deltaCheck(t, c.UpsertVectors(deltaTestSpace, []VectorRecord{deltaVector("a", 1, 0)}))
		deltaCheckState(t, c, 2, 1)
		deltaSearch(t, deltaRead(t, c), deltaTestSpace, "a")
		deltaCheck(t, c.CompactVectors())
		deltaCheck(t, c.CompactVectors())
		deltaCheckState(t, c, 3, 0)
		deltaSearch(t, deltaRead(t, c), deltaTestSpace, "a")
		deltaCheck(t, c.DeleteDocuments("a"))
		deltaCheck(t, c.CompactVectors())
		deltaCheckState(t, c, 4, 0)
		deltaSearch(t, deltaRead(t, c), deltaTestSpace)
	})
}

func TestCollectionDeltaMixedSpaceStorage(t *testing.T) {
	cfg := DefaultCollectionConfig(t.TempDir())
	cfg.VectorStorage = vectorBackendFlatName
	cfg.LibraryPath = deltaLibrary(t)
	c := deltaOpenWriter(t, cfg)
	specs := []VectorSpaceSpec{
		{ID: "flat", Dims: 2, Storage: vectorBackendFlatName},
		{ID: "bf16", Dims: 2, Storage: vectorBackendUSearchName, Quantization: VectorQuantizationBF16},
	}
	_, err := c.UpsertDocuments([]*Document{collectionTestDoc("a", "a"), collectionTestDoc("b", "b")}, "1", "1")
	deltaCheck(t, err)
	for _, spec := range specs {
		deltaCheck(t, c.CreateVectorSpace(spec))
		deltaCheck(t, c.CreateVectorSpace(spec))
		deltaCheck(t, c.UpsertVectors(spec.ID, []VectorRecord{deltaVector("a", 1, 0)}))
		deltaCheck(t, c.UpsertVectors(spec.ID, []VectorRecord{deltaVector("b", 0, 1)}))
	}
	deltaCheck(t, c.CompactVectors("bf16"))
	if c.spaces["flat"].active().DeltaRecords != 2 || c.spaces["bf16"].active().ID != 2 {
		t.Fatal("targeted compaction changed the wrong space")
	}
	deltaCheck(t, c.Close())
	cfg.USearchOptions.Quantization = VectorQuantizationI8
	c = deltaOpenWriter(t, cfg)
	deltaCheck(t, c.CompactVectors())
	deltaCheck(t, VerifyCollection(context.Background(), cfg))
	r, err := OpenCollectionReader(cfg)
	deltaCheck(t, err)
	t.Cleanup(func() { deltaCheck(t, r.Close()) })
	for _, spec := range specs {
		s := r.spaces[spec.ID]
		if s.Storage != spec.Storage || s.Quantization != spec.Quantization || s.active().ID != 2 || s.active().DeltaRecords != 0 {
			t.Fatalf("persisted space: %+v", s)
		}
		deltaSearch(t, r, spec.ID, "a", "b")
	}
	if r.views["flat"].vector.(*collectionVectorView).parts[0].handle != nil {
		t.Fatal("flat space did not open Flat Base")
	}
	part := r.views["bf16"].vector.(*collectionVectorView).parts[0]
	if part.handle == nil || !usearchPayloadHeaderMatches(part.vecMM, 2, VectorCosine, VectorQuantizationBF16) {
		t.Fatal("BF16 space did not open its native Base with persisted quantization")
	}
}

func TestCollectionDeltaInvalidFrames(t *testing.T) {
	cfg := DefaultCollectionConfig(t.TempDir())
	cfg.VectorStorage = vectorBackendFlatName
	c := deltaSetup(t, cfg)
	deltaCheck(t, c.UpsertVectors(deltaTestSpace, []VectorRecord{deltaVector("b", 1, 0)}))
	space := deltaCheckState(t, c, 1, 1)
	dir := collectionSpacePath(cfg.Path, deltaTestSpace)
	path := collectionDeltaPath(dir, 1)
	valid, err := os.ReadFile(path) // #nosec G703
	deltaCheck(t, err)
	for _, tc := range []struct {
		name   string
		change func([]byte)
	}{
		{"record count", func(payload []byte) { binary.LittleEndian.PutUint32(payload, 0) }},
		{"empty ID", func(payload []byte) { binary.LittleEndian.PutUint32(payload[4:], 0) }},
		{"empty revision", func(payload []byte) { binary.LittleEndian.PutUint32(payload[9:], 0) }},
		{"wrong dimensions", func(payload []byte) { binary.LittleEndian.PutUint32(payload[14:], 3) }},
		{"nonfinite float", func(payload []byte) { binary.LittleEndian.PutUint32(payload[18:], 0x7f800000) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := bytes.Clone(valid)
			frame := data[len(collectionDeltaHeader):]
			payload := frame[collectionDeltaFrameHead:]
			tc.change(payload)
			binary.LittleEndian.PutUint32(frame[4:8], crc32.ChecksumIEEE(payload))
			deltaCheck(t, os.WriteFile(path, data, 0o600)) // #nosec G703
			if _, err := readCollectionDelta(context.Background(), dir, 2, space); !errors.Is(err, ErrCollectionCorrupt) {
				t.Fatalf("accepted invalid frame: %v", err)
			}
		})
	}
	deltaCheck(t, os.WriteFile(path, append(valid, 0), 0o600)) // #nosec G703
	for _, length := range []int64{space.DeltaLength - 1, space.DeltaLength + 1, space.DeltaLength + 2} {
		bad := space
		bad.DeltaLength = length
		if _, err := readCollectionDelta(context.Background(), dir, 2, bad); !errors.Is(err, ErrCollectionCorrupt) {
			t.Fatalf("accepted invalid committed prefix %d: %v", length, err)
		}
	}
}

func TestCollectionDeltaAppendDoesNotReadBase(t *testing.T) {
	cfg := DefaultCollectionConfig(t.TempDir())
	cfg.VectorStorage = vectorBackendFlatName
	c := deltaSetup(t, cfg)
	deltaCheck(t, c.UpsertVectors(deltaTestSpace, []VectorRecord{deltaVector("a", 0, 1)}))
	deltaCheck(t, c.CompactVectors(deltaTestSpace))
	base := deltaCheckState(t, c, 2, 0)
	path := collectionPartMetaPath(collectionSpacePath(cfg.Path, deltaTestSpace), base.Parts[0].ID)
	deltaCheck(t, os.WriteFile(path, []byte("{"), 0o600)) // #nosec G703
	deltaCheck(t, c.UpsertVectors(deltaTestSpace, []VectorRecord{deltaVector("b", 1, 0)}))
	deltaCheckState(t, c, 2, 1)
	if err := c.CompactVectors(); !errors.Is(err, ErrCollectionCorrupt) {
		t.Fatalf("compaction ignored invalid Base metadata: %v", err)
	}
}

func TestCollectionDeltaConfigValidation(t *testing.T) {
	cfg := DefaultCollectionConfig(t.TempDir())
	for _, bad := range []CollectionConfig{{Path: cfg.Path, DeltaMaxRecords: -1}, {Path: cfg.Path, DeltaMaxBytes: -1}} {
		if _, err := bad.normalized(); err == nil {
			t.Fatal("accepted negative Delta limit")
		}
	}
	c := deltaOpenWriter(t, cfg)
	for _, spec := range []VectorSpaceSpec{
		{ID: "bad-storage", Dims: 2, Storage: "other"},
		{ID: "flat-bf16", Dims: 2, Storage: vectorBackendFlatName, Quantization: VectorQuantizationBF16},
		{ID: "flat-i8", Dims: 2, Storage: vectorBackendFlatName, Quantization: VectorQuantizationI8},
		{ID: "bad-quantization", Dims: 2, Quantization: "other"},
		{ID: "native-sq8", Dims: 2, Quantization: VectorQuantizationSQ8},
		{ID: "b1-l2", Dims: 2, Similarity: VectorL2, Quantization: VectorQuantizationB1},
		{ID: "b1-dot", Dims: 2, Similarity: VectorDot, Quantization: VectorQuantizationB1},
		{ID: "negative-segment-size", Dims: 2, SegmentMaxVectors: -1},
		{ID: "negative-flat-threshold", Dims: 2, FlatThreshold: -1},
		{ID: "flat-threshold", Dims: 2, Storage: vectorBackendFlatName, FlatThreshold: 2},
		{ID: "flat-rescore", Dims: 2, Storage: vectorBackendFlatName, RescoreQuantization: VectorQuantizationSQ8},
		{ID: "bad-rescore", Dims: 2, RescoreQuantization: VectorQuantizationBF16},
		{ID: "oversample-without-rescore", Dims: 2, RescoreOversample: 10},
		{ID: "negative-oversample", Dims: 2, RescoreQuantization: VectorQuantizationSQ8, RescoreOversample: -1},
	} {
		if err := c.CreateVectorSpace(spec); err == nil {
			t.Fatalf("accepted invalid space %+v", spec)
		}
	}
	for _, quantization := range []VectorQuantization{"", VectorQuantizationF32, VectorQuantizationSQ8} {
		flat := VectorSpaceSpec{ID: "flat-q" + string(quantization), Dims: 2, Storage: vectorBackendFlatName, Quantization: quantization}
		deltaCheck(t, c.CreateVectorSpace(flat))
		if c.spaces[flat.ID].Quantization != quantization {
			t.Fatalf("flat space did not preserve quantization %q", quantization)
		}
	}
	for _, quantization := range []VectorQuantization{VectorQuantizationF32, VectorQuantizationSQ8} {
		rescore := VectorSpaceSpec{ID: "rescore-" + string(quantization), Dims: 2, RescoreQuantization: quantization, RescoreOversample: 20}
		deltaCheck(t, c.CreateVectorSpace(rescore))
	}
	spec := VectorSpaceSpec{ID: "inherited", Dims: 2}
	deltaCheck(t, c.CreateVectorSpace(spec))
	space := c.spaces[spec.ID]
	if space.Quantization != VectorQuantizationF32 || space.Spec.Quantization != "" || space.Spec.Storage != "" {
		t.Fatalf("inherited native spec: %+v", space)
	}
	deltaCheck(t, c.Close())
	cfg.USearchOptions.Quantization = VectorQuantizationBF16
	c = deltaOpenWriter(t, cfg)
	if err := c.CreateVectorSpace(spec); err == nil {
		t.Fatal("duplicate creation accepted a different effective quantization")
	}
	if err := c.CreateVectorSpace(VectorSpaceSpec{ID: spec.ID, Dims: 2, Quantization: VectorQuantizationF32}); err == nil {
		t.Fatal("duplicate creation accepted a different specification")
	}
}
