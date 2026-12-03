package bluge

import (
	"context"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	collectionRescoreTestCount = 320
	collectionRescoreTestLast  = 128
	collectionRescoreTestK     = 10
	collectionRescoreTestFirst = collectionRescoreTestLast - collectionRescoreTestK
	collectionRescoreTestGroup = "rescore-group"
)

func TestCollectionRescoreFlatFallback(t *testing.T) {
	cfg := DefaultCollectionConfig(t.TempDir())
	cfg.LibraryPath = filepath.Join(cfg.Path, "missing-usearch")
	c := deltaOpenWriter(t, cfg)
	spec := VectorSpaceSpec{ID: deltaTestSpace, Dims: 2, FlatThreshold: 2,
		Quantization: VectorQuantizationB1, RescoreQuantization: VectorQuantizationSQ8}
	deltaCheck(t, c.CreateVectorSpace(spec))
	_, err := c.UpsertDocuments([]*Document{collectionTestDoc("a", "text")}, "1")
	deltaCheck(t, err)
	deltaCheck(t, c.UpsertVectors(spec.ID, []VectorRecord{deltaVector("a", 1, 0)}))
	deltaCheck(t, c.CompactVectors())
	ref := c.spaces[spec.ID].active().Parts[0]
	if ref.Format != vectorBackendFlatName || ref.RescoreSize != 0 || ref.VecSize != collectionFlatHeader+2*embeddedFloat32Bytes {
		t.Fatalf("unexpected fallback part in rescore space: %+v", ref)
	}
	path := collectionPartVecPath(collectionSpacePath(cfg.Path, spec.ID), ref.ID)
	data, err := os.ReadFile(path)
	deltaCheck(t, err)
	if encoding := binary.LittleEndian.Uint32(data[20:24]); encoding != collectionFlatEncodingF32 {
		t.Fatalf("fallback part encoding = %d, want F32", encoding)
	}
	deltaCheck(t, VerifyCollection(context.Background(), cfg))
	deltaSearch(t, deltaRead(t, c), spec.ID, "a")
}

func TestCollectionB1Rescore(t *testing.T) {
	library := deltaLibrary(t)
	ctx := context.Background()
	query := collectionRescoreTestVector(-1)
	want := make([]Identifier, collectionRescoreTestK)
	for pos := range want {
		want[pos] = phase1ID(collectionRescoreTestFirst + pos)
	}
	var baseline int
	for _, quantization := range []VectorQuantization{"", VectorQuantizationSQ8, VectorQuantizationF32} {
		name := string(quantization)
		if name == "" {
			name = "b1-only"
		}
		t.Run(name, func(t *testing.T) {
			cfg := DefaultCollectionConfig(t.TempDir())
			cfg.LibraryPath = library
			cfg.USearchOptions.ExpansionSearch = collectionRescoreTestCount
			c := deltaOpenWriter(t, cfg)
			spec := VectorSpaceSpec{ID: deltaTestSpace, Dims: len(query), Similarity: VectorCosine,
				Quantization: VectorQuantizationB1, RescoreQuantization: quantization}
			if quantization == VectorQuantizationF32 {
				spec.RescoreOversample = math.MaxInt
			}
			deltaCheck(t, c.CreateVectorSpace(spec))
			collectionRescoreTestIngest(t, c)
			ref := c.spaces[spec.ID].active().Parts[0]
			oldReader := deltaRead(t, c)
			hits := sq8CollectionSearch(t, oldReader, query, collectionRescoreTestK, nil)
			recall := 0
			for _, hit := range hits {
				if slices.Contains(want, hit.ID) {
					recall++
				}
			}
			if quantization == "" {
				if ref.RescoreSize != 0 {
					t.Fatalf("B1-only part has a rescore payload: %+v", ref)
				}
				baseline = recall
				return
			}
			wantSize, _ := collectionFlatSize(ref.Count, spec.Dims, quantization)
			if ref.Format != vectorBackendUSearchName || ref.RescoreSize != int64(wantSize) {
				t.Fatalf("invalid rescore part: %+v", ref)
			}
			if recall != collectionRescoreTestK || recall-baseline < 5 {
				t.Fatalf("Top-10 recall was %d/10 with %s rescore, %d/10 with B1 alone", recall, quantization, baseline)
			}
			assertVectorIDs(t, hits, want...)
			collectionRescoreTestFilters(t, oldReader, query, want)
			collectionRescoreTestRebuild(t, c, oldReader, hits, query, want)
			deltaCheck(t, c.Close())
			deltaCheck(t, VerifyCollection(ctx, cfg))
			ref = c.spaces[spec.ID].active().Parts[0]
			path := collectionPartRescorePath(collectionSpacePath(cfg.Path, spec.ID), ref.ID)
			collectionRescoreCorrupt(t, path)
			if err := VerifyCollection(ctx, cfg); !errors.Is(err, ErrCollectionCorrupt) || !strings.Contains(err.Error(), "checksum") {
				t.Fatalf("VerifyCollection did not detect rescore payload corruption: %v", err)
			}
		})
	}
}

func collectionRescoreTestVector(doc int) []float32 {
	values := make([]float32, flatSQ8TestDims)
	for dim := range values {
		switch {
		case doc < 0 || (doc >= collectionRescoreTestFirst && doc < collectionRescoreTestLast):
			values[dim] = 1
			if dim >= len(values)/2 {
				values[dim] = 0.125
				if doc >= 0 && (dim == len(values)/2+doc || dim == len(values)/2+doc+128) {
					values[dim] = -0.125
				}
			}
		case doc < collectionRescoreTestLast:
			values[dim] = 1
			if dim < len(values)/2 {
				values[dim] = 0.125
				if dim == doc {
					values[dim] = -0.125
				}
			}
		case (dim/128+doc/64)%4 == 0:
			values[dim] = 0.25
		default:
			values[dim] = -1
		}
	}
	return values
}

func collectionRescoreTestIngest(t *testing.T, c *Collection) {
	t.Helper()
	docs := make([]*Document, collectionRescoreTestCount)
	records := make([]VectorRecord, len(docs))
	for pos := range docs {
		id := phase1ID(pos)
		doc := NewDocument(string(id))
		if pos < collectionRescoreTestFirst || pos >= collectionRescoreTestFirst+2 {
			doc.AddField(NewKeywordField(collectionRescoreTestGroup, "most"))
		}
		if pos >= collectionRescoreTestLast-5 && pos < collectionRescoreTestLast {
			doc.AddField(NewKeywordField(collectionRescoreTestGroup, "few"))
		}
		docs[pos] = doc
		records[pos] = VectorRecord{ID: id, Vector: collectionRescoreTestVector(pos)}
	}
	revisions, err := c.UpsertDocuments(docs)
	deltaCheck(t, err)
	for pos, revision := range revisions {
		records[pos].Revision = revision.Revision
	}
	deltaCheck(t, c.UpsertVectors(deltaTestSpace, records))
	deltaCheck(t, c.CompactVectors())
}

func collectionRescoreTestFilters(t *testing.T, reader *CollectionReader, query []float32, want []Identifier) {
	t.Helper()
	for _, test := range []struct {
		term string
		mode collectionFilterMode
		want []Identifier
	}{
		{"few", collectionFilterAllowed, want[5:]},
		{"most", collectionFilterExcluded, want[2:]},
	} {
		filter := NewTermQuery(test.term).SetField(collectionRescoreTestGroup)
		prepared, plan := collectionEnginePrepared(t, reader, filter)
		if len(plan.parts) != 1 || plan.parts[0].mode != test.mode {
			t.Fatalf("unexpected %s filter plan: %+v", test.term, plan)
		}
		hits, err := reader.VectorSearchPrepared(context.Background(), deltaTestSpace,
			collectionVectorField, query, len(test.want), prepared)
		deltaCheck(t, err)
		assertVectorIDs(t, hits, test.want...)
	}
}

func collectionRescoreTestRebuild(t *testing.T, c *Collection, oldReader *CollectionReader, before []VectorHit,
	query []float32, want []Identifier) {
	t.Helper()
	ctx := context.Background()
	oldRef := c.spaces[deltaTestSpace].active().Parts[0]
	dir := collectionSpacePath(c.config.Path, deltaTestSpace)
	oldPath := collectionPartRescorePath(dir, oldRef.ID)
	_, err := c.UpsertDocuments([]*Document{NewDocument(string(want[0]))}, "changed")
	deltaCheck(t, err)
	deltaCheck(t, c.DeleteDocuments(want[1]))
	deltaCheck(t, c.UpsertVectors(deltaTestSpace, []VectorRecord{
		{ID: want[0], Revision: "changed", Vector: collectionRescoreTestVector(collectionRescoreTestLast)},
	}))
	deltaCheck(t, c.CompactVectors())
	deltaCheck(t, c.LastMaintenanceError())
	active := c.spaces[deltaTestSpace].active()
	if len(active.Parts) != 1 || active.Parts[0].ID == oldRef.ID || active.Parts[0].Count != collectionRescoreTestCount-1 ||
		active.DeltaLength != 0 || active.Parts[0].RescoreSize == 0 {
		t.Fatalf("compaction did not rebuild the native part and rescore payload: %+v", active)
	}
	_, err = os.Stat(oldPath)
	deltaCheck(t, err)
	if hits := sq8CollectionSearch(t, oldReader, query, len(want), nil); !slices.Equal(hits, before) {
		t.Fatalf("pinned reader changed after rebuild: %v", hits)
	}
	deltaCheck(t, oldReader.Close())
	orphanID := active.Parts[0].ID + 10
	orphan := collectionPartRescorePath(dir, orphanID)
	deltaCheck(t, os.WriteFile(orphan, []byte{0}, 0o600))
	_, diskPartID, err := collectionDiskIDs(dir)
	deltaCheck(t, err)
	if diskPartID != orphanID {
		t.Fatalf("disk IDs ignored orphan rescore payload: got %d, want %d", diskPartID, orphanID)
	}
	_, err = c.Maintain(ctx)
	deltaCheck(t, err)
	for _, path := range []string{oldPath, orphan} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("maintenance did not remove %s: %v", path, err)
		}
	}
	reopened, err := OpenCollectionReader(c.config, deltaTestSpace)
	deltaCheck(t, err)
	defer phase1Close(t, reopened)
	hits := sq8CollectionSearch(t, reopened, query, len(want), nil)
	assertVectorIDs(t, hits[:len(want)-2], want[2:]...)
	for pos, hit := range hits {
		if hit.ID == want[0] || hit.ID == want[1] {
			t.Fatalf("stale hit after compaction: %+v", hit)
		}
		if pos < len(want)-2 && (hit.Score < 0.9997 || math.Abs(hit.Score-before[pos+2].Score) > 1e-7) {
			t.Fatalf("compaction lost rescore precision for %q: before %g, after %g", hit.ID, before[pos+2].Score, hit.Score)
		}
	}
}

func collectionRescoreCorrupt(t *testing.T, path string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	deltaCheck(t, err)
	defer phase1Close(t, file)
	var data [1]byte
	_, err = file.ReadAt(data[:], collectionFlatHeader)
	deltaCheck(t, err)
	data[0] ^= 1
	_, err = file.WriteAt(data[:], collectionFlatHeader)
	deltaCheck(t, err)
}
