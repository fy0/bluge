package bluge

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"unsafe"

	"github.com/fy0/bluge/index"
	"github.com/fy0/bluge/segment"
)

const deltaTestField = "embedding"

type fakeUSearchDeltaBackend struct {
	api     *fakeUSearchAPI
	root    string
	options USearchVectorOptions
}

func (b *fakeUSearchDeltaBackend) Name() string { return vectorBackendUSearchName }

func (b *fakeUSearchDeltaBackend) Open(Config) (VectorIndex, error) {
	return openUSearchVectorIndex(b.api, b.root, b.options)
}

func (b *fakeUSearchDeltaBackend) openReadOnly(Config) (VectorIndex, error) {
	return openUSearchVectorIndexReadOnly(b.api, b.root, b.options)
}

func deltaTestConfig(t *testing.T, options USearchVectorOptions) (Config, *fakeUSearchDeltaBackend) {
	t.Helper()
	root := t.TempDir()
	options, err := options.normalized()
	deltaMust(t, err)
	backend := &fakeUSearchDeltaBackend{api: &fakeUSearchAPI{}, root: filepath.Join(root, "vectors"), options: options}
	return DefaultConfig(filepath.Join(root, "text")).WithVectorBackend(backend), backend
}

func deltaMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func deltaTestOpenWriter(t *testing.T, config Config) *Writer {
	t.Helper()
	writer, err := OpenWriter(config)
	deltaMust(t, err)
	return writer
}

func deltaTestSidecar(writer *Writer) *usearchVectorIndex {
	return writer.vector.(*vectorState).index.(*usearchVectorIndex)
}

func deltaTestOp(id Identifier, field string, vector ...float32) VectorChange {
	return VectorChange{ID: id, Field: field, Similarity: VectorL2, Vector: vector}
}

func deltaTestDoc(id Identifier, vector ...float32) *Document {
	return NewDocument(string(id)).AddField(NewVectorFieldWithSimilarity(deltaTestField, vector, VectorL2))
}

func deltaTestFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	deltaMust(t, err)
	return data
}

func deltaTestFiles(t *testing.T, root string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(root)
	deltaMust(t, err)
	result := make(map[string]string, len(entries))
	for _, entry := range entries {
		result[entry.Name()] = string(deltaTestFile(t, filepath.Join(root, entry.Name())))
	}
	return result
}

func deltaTestReaderHits(t *testing.T, reader *Reader, field string, query []float32, ids ...Identifier) []VectorHit {
	t.Helper()
	hits, err := reader.VectorSearch(context.Background(), field, query, 10, nil)
	deltaMust(t, err)
	assertVectorIDs(t, hits, ids...)
	return hits
}

func TestUSearchDeltaBatchesReplay(t *testing.T) {
	config, backend := deltaTestConfig(t, USearchVectorOptions{})
	writer := deltaTestOpenWriter(t, config)
	if files := deltaTestFiles(t, backend.root); len(files) != 0 {
		t.Fatalf("empty writer created files: %v", files)
	}
	deltaMust(t, writer.InsertMany([]*Document{
		deltaTestDoc("first", 1, 0), deltaTestDoc("second", 0, 1), NewDocument("text"),
	}))
	deltaMust(t, writer.Update(Identifier("first"), deltaTestDoc("first", 2, 0)))
	deltaMust(t, writer.Delete(Identifier("second")))
	deltaMust(t, writer.Update(Identifier("first"), deltaTestDoc("first", 3, 0)))
	if backend.api.saveCalls != 0 || backend.api.compactCalls != 0 {
		t.Fatalf("incremental writes called save/compact: %d/%d", backend.api.saveCalls, backend.api.compactCalls)
	}
	query := []float32{2, 0}
	hits, err := deltaTestSidecar(writer).Search(deltaTestField, query, 10, nil)
	deltaMust(t, err)
	assertVectorIDs(t, hits, "first")
	if hits[0].Score != -1 {
		t.Fatalf("live score: %v", hits)
	}

	files, calls := deltaTestFiles(t, backend.root), backend.api.calls.Load()
	deltaMust(t, writer.Update(Identifier("text"), NewDocument("text").AddField(NewTextField("body", "updated"))))
	deltaMust(t, writer.Delete(Identifier("text")))
	if backend.api.calls.Load() != calls || !maps.Equal(files, deltaTestFiles(t, backend.root)) {
		t.Fatal("text-only update/delete touched the native index or delta log")
	}
	reader, err := writer.Reader()
	deltaMust(t, err)
	count, err := reader.Count()
	deltaMust(t, err)
	if count != 1 {
		t.Fatalf("text document count: %d", count)
	}
	deltaTestReaderHits(t, reader, deltaTestField, query, "first")
	deltaMust(t, reader.Close())
	deltaMust(t, writer.Close())
	reader, err = OpenReader(config)
	deltaMust(t, err)
	if got := deltaTestReaderHits(t, reader, deltaTestField, query, "first"); got[0].Score != hits[0].Score {
		t.Fatalf("replayed score: %v; live: %v", got, hits)
	}
	deltaMust(t, reader.Close())
	if !maps.Equal(files, deltaTestFiles(t, backend.root)) {
		t.Fatal("opening/closing readers or closing the writer changed vector files")
	}
}

func TestUSearchDeltaNormalizesAndPrunesIDs(t *testing.T) {
	_, backend := deltaTestConfig(t, USearchVectorOptions{})
	u, err := openUSearchVectorIndex(backend.api, backend.root, backend.options)
	deltaMust(t, err)
	deltaMust(t, u.ApplyVectorChanges([]VectorChange{
		deltaTestOp("one", "a", 1), deltaTestOp("one", "b", 2), deltaTestOp("two", "a", 4),
	}))
	first, next := u.manifest.IDs["one"], u.manifest.NextKey
	deltaMust(t, u.ApplyVectorChanges([]VectorChange{{ID: "one", Field: "a", Delete: true}}))
	if u.manifest.IDs["one"] != first {
		t.Fatal("field deletion removed the document key")
	}
	hits, err := u.Search("b", []float32{2}, 10, nil)
	deltaMust(t, err)
	assertVectorIDs(t, hits, "one")
	deltaMust(t, u.ApplyVectorChanges([]VectorChange{
		deltaTestOp("transient", "a", 9), {ID: "transient", Delete: true}, {ID: "missing", Delete: true},
		{ID: "one", Delete: true}, {ID: "two", Delete: true}, deltaTestOp("two", "b", 3), deltaTestOp("two", "b", 5),
	}))
	if _, exists := u.reverse[first]; exists || u.manifest.NextKey != next || len(u.manifest.IDs) != 1 {
		t.Fatalf("unexpected key mappings: manifest=%+v, reverse=%v", u.manifest, u.reverse)
	}
	hits, err = u.Search("b", []float32{5}, 10, nil)
	deltaMust(t, err)
	assertVectorIDs(t, hits, "two")
	if hits[0].Score != 0 {
		t.Fatalf("final upsert did not win: %v", hits)
	}
	deltaMust(t, u.ApplyVectorChanges([]VectorChange{deltaTestOp("one", "a", 1)}))
	if u.manifest.IDs["one"] != next || u.manifest.NextKey != next+1 {
		t.Fatalf("key reused after full deletion: %+v", u.manifest)
	}
	deltaMust(t, u.Close())
	u, err = openUSearchVectorIndexReadOnly(backend.api, backend.root, backend.options)
	deltaMust(t, err)
	if u.manifest.IDs["one"] != next || u.manifest.NextKey != next+1 || u.deltaSeq != 4 {
		t.Fatalf("unexpected replayed manifest or sequence: %+v, %d", u.manifest, u.deltaSeq)
	}
	deltaMust(t, u.Close())
}

func TestUSearchDeltaAutoCheckpoint(t *testing.T) {
	frameSize := usearchDeltaFrameSize([]VectorChange{deltaTestOp("one", deltaTestField, 1)})
	for name, options := range map[string]USearchVectorOptions{
		"ops":   {CheckpointMaxDeltaOps: 2},
		"bytes": {CheckpointMaxDeltaBytes: int64(len(usearchDeltaHeader)) + 2*(frameSize+usearchDeltaFrameHead+usearchDeltaSeqSize)},
	} {
		t.Run(name, func(t *testing.T) {
			config, backend := deltaTestConfig(t, options)
			writer := deltaTestOpenWriter(t, config)
			deltaMust(t, writer.Insert(deltaTestDoc("one", 1)))
			if backend.api.saveCalls != 0 || len(deltaTestFile(t, usearchDeltaPath(backend.root, 0))) == 0 {
				t.Fatal("first batch did not stay in the delta log")
			}
			deltaMust(t, writer.Insert(deltaTestDoc("two", 2)))
			deltaTestCheckpointFiles(t, backend.root, 1, 2)
			deltaMust(t, writer.Insert(deltaTestDoc("new", 3)))
			deltaMust(t, writer.CheckpointVectors())
			deltaTestCheckpointFiles(t, backend.root, 2, 3)
			deltaMust(t, writer.Close())
			adds := len(backend.api.addBatchKeys)
			reader, err := OpenReader(config)
			deltaMust(t, err)
			deltaTestReaderHits(t, reader, deltaTestField, []float32{0}, "one", "two", "new")
			deltaMust(t, reader.Close())
			if len(backend.api.addBatchKeys) != adds {
				t.Fatal("checkpointed reader replayed mutations")
			}
		})
	}
}

func deltaTestCheckpointFiles(t *testing.T, root string, generation, seq uint64) {
	t.Helper()
	manifest, err := readUsearchManifest(root)
	deltaMust(t, err)
	if manifest.Generation != generation || manifest.DeltaSeq != seq || manifest.Version != 1 {
		t.Fatalf("checkpoint manifest: %+v, expected generation/seq %d/%d", manifest, generation, seq)
	}
	files := deltaTestFiles(t, root)
	if _, ok := files[filepath.Base(usearchGenerationFieldPath(root, deltaTestField, generation))]; !ok || len(files) != 2 {
		t.Fatalf("expected only manifest and current native field, got %v", slices.Sorted(maps.Keys(files)))
	}
}

func TestUSearchDeltaOversizedBatchSkipsLog(t *testing.T) {
	for _, standalone := range []bool{false, true} {
		t.Run(fmt.Sprint(standalone), func(t *testing.T) {
			config, backend := deltaTestConfig(t, USearchVectorOptions{CheckpointMaxDeltaBytes: 1})
			writer := deltaTestOpenWriter(t, config)
			if standalone {
				deltaMust(t, deltaTestSidecar(writer).ApplyVectorChanges([]VectorChange{deltaTestOp("one", deltaTestField, 1)}))
			} else {
				deltaMust(t, writer.Insert(deltaTestDoc("one", 1)))
			}
			deltaTestCheckpointFiles(t, backend.root, 1, 1)
			deltaMust(t, writer.Close())
		})
	}
}

func TestUSearchDeltaOfflineWriter(t *testing.T) {
	for name, options := range map[string]USearchVectorOptions{
		"delta": {}, "checkpoint": {CheckpointMaxDeltaBytes: 1},
	} {
		t.Run(name, func(t *testing.T) {
			config, backend := deltaTestConfig(t, options)
			writer, err := OpenOfflineWriter(config, 2, 2)
			deltaMust(t, err)
			deltaMust(t, writer.InsertMany([]*Document{deltaTestDoc("one", 1), deltaTestDoc("two", 2), deltaTestDoc("three", 3)}))
			deltaMust(t, writer.Close())
			if options.CheckpointMaxDeltaBytes != 0 {
				deltaTestCheckpointFiles(t, backend.root, 1, 1)
			} else {
				replay, err := replayUsearchDelta(usearchDeltaPath(backend.root, 0), 0, true)
				deltaMust(t, err)
				if len(replay.committed) != 1 || len(replay.committed[0].ops) != 3 || replay.pending != nil {
					t.Fatalf("unexpected offline replay: %+v", replay)
				}
			}
			reader, err := OpenReader(config)
			deltaMust(t, err)
			deltaTestReaderHits(t, reader, deltaTestField, []float32{1}, "one", "two", "three")
			deltaMust(t, reader.Close())
		})
	}
}

func TestUSearchDeltaDefersCompact(t *testing.T) {
	config, backend := deltaTestConfig(t, USearchVectorOptions{CompactRemovalRatio: 0.5})
	writer := deltaTestOpenWriter(t, config)
	var docs []*Document
	for row := 0; row < 10; row++ {
		docs = append(docs, deltaTestDoc(Identifier(fmt.Sprint(row)), float32(row)))
	}
	deltaMust(t, writer.InsertMany(docs))
	deltaMust(t, writer.Delete(Identifier("0")))
	u := deltaTestSidecar(writer)
	deltaMust(t, u.checkpointLocked(false))
	if backend.api.compactCalls != 0 || u.removedSinceCompact[deltaTestField] != 1 {
		t.Fatal("checkpoint below the threshold did not defer compaction")
	}
	batch := NewBatch()
	for _, id := range []Identifier{"1", "2", "3"} {
		batch.Delete(id)
	}
	deltaMust(t, writer.Batch(batch))
	if backend.api.compactCalls != 0 {
		t.Fatal("batch compacted without a checkpoint")
	}
	deltaMust(t, u.checkpointLocked(false))
	if backend.api.compactCalls != 1 || u.removedSinceCompact[deltaTestField] != 0 {
		t.Fatal("checkpoint did not compact exactly once above the threshold")
	}
	deltaMust(t, writer.Delete(Identifier("4")))
	deltaMust(t, writer.CheckpointVectors())
	if backend.api.compactCalls != 2 {
		t.Fatal("explicit checkpoint did not force compaction")
	}
	deltaMust(t, writer.Delete(Identifier("5")))
	backend.api.compactErr = true
	if err := writer.CheckpointVectors(); err == nil || u.brokenErr == nil {
		t.Fatal("native compaction failure did not stop the writer")
	}
	deltaMust(t, writer.Close())
}

func TestUSearchDeltaCheckpointSaveFailureKeepsOldGeneration(t *testing.T) {
	config, backend := deltaTestConfig(t, USearchVectorOptions{})
	writer := deltaTestOpenWriter(t, config)
	deltaMust(t, writer.Insert(deltaTestDoc("one", 1).AddField(NewVectorField("second", []float32{1}))))
	deltaMust(t, writer.CheckpointVectors())
	deltaMust(t, writer.Insert(deltaTestDoc("two", 2).AddField(NewVectorField("second", []float32{-1}))))
	before := deltaTestFiles(t, backend.root)
	backend.api.saveErr = backend.api.saveCalls + 2
	if err := writer.CheckpointVectors(); err == nil || !strings.Contains(err.Error(), `"second"`) {
		t.Fatalf("expected failure writing the second field, got %v", err)
	}
	if !maps.Equal(before, deltaTestFiles(t, backend.root)) {
		t.Fatal("failed checkpoint changed the active generation or left partial files")
	}
	deltaMust(t, writer.Close())
	writer = deltaTestOpenWriter(t, config)
	reader, err := writer.Reader()
	deltaMust(t, err)
	deltaTestReaderHits(t, reader, deltaTestField, []float32{1}, "one", "two")
	deltaTestReaderHits(t, reader, "second", []float32{-1}, "two", "one")
	deltaMust(t, reader.Close())
	deltaMust(t, writer.CheckpointVectors())
	deltaMust(t, writer.Close())
}

func deltaTestFrame(kind usearchDeltaKind, seq uint64, ops ...VectorChange) []byte {
	return encodeUsearchDeltaBatch(kind, seq, ops, int(usearchDeltaFrameSize(ops)))
}

func TestUSearchDeltaRepairsTornTailOnlyOnWritableOpen(t *testing.T) {
	for name, tailSize := range map[string]int{"frame header": 4, "frame body": usearchDeltaFrameHead + 3} {
		t.Run(name, func(t *testing.T) {
			config, backend := deltaTestConfig(t, USearchVectorOptions{})
			writer := deltaTestOpenWriter(t, config)
			deltaMust(t, writer.Insert(deltaTestDoc("one", 1)))
			deltaMust(t, writer.Close())
			path := usearchDeltaPath(backend.root, 0)
			valid := deltaTestFile(t, path)
			frame := deltaTestFrame(deltaRecordPrepare, 2, deltaTestOp("two", deltaTestField, 2))
			torn := append(slices.Clone(valid), frame[:tailSize]...)
			deltaMust(t, os.WriteFile(path, torn, 0o600))
			reader, err := OpenReader(config)
			deltaMust(t, err)
			deltaTestReaderHits(t, reader, deltaTestField, []float32{1}, "one")
			deltaMust(t, reader.Close())
			if !bytes.Equal(torn, deltaTestFile(t, path)) {
				t.Fatal("read-only open rewrote the torn tail")
			}
			writer = deltaTestOpenWriter(t, config)
			if !bytes.Equal(valid, deltaTestFile(t, path)) {
				t.Fatal("writable open did not truncate to the last complete frame")
			}
			deltaMust(t, writer.Insert(deltaTestDoc("two", 2)))
			deltaMust(t, writer.Close())
			reader, err = OpenReader(config)
			deltaMust(t, err)
			deltaTestReaderHits(t, reader, deltaTestField, []float32{2}, "two", "one")
			deltaMust(t, reader.Close())
		})
	}
}

func TestUSearchDeltaEmptyAndPartialHeader(t *testing.T) {
	config, backend := deltaTestConfig(t, USearchVectorOptions{})
	writer := deltaTestOpenWriter(t, config)
	deltaMust(t, writer.Insert(NewDocument("text")))
	deltaMust(t, writer.Close())
	path := usearchDeltaPath(backend.root, 0)
	for _, contents := range []string{"", usearchDeltaHeader[:5]} {
		deltaMust(t, os.WriteFile(path, []byte(contents), 0o600))
		reader, err := OpenReader(config)
		deltaMust(t, err)
		deltaMust(t, reader.Close())
		if got := deltaTestFile(t, path); string(got) != contents {
			t.Fatalf("read-only open rewrote header: %x", got)
		}
		writer = deltaTestOpenWriter(t, config)
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("writable open left a partial header: %v", err)
		}
		deltaMust(t, writer.Close())
	}
	deltaMust(t, os.Remove(backend.root))
	reader, err := OpenReader(config)
	deltaMust(t, err)
	deltaMust(t, reader.Close())
	if _, err := os.Stat(backend.root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only open created an absent sidecar directory: %v", err)
	}
}

func TestUSearchDeltaCorruptionNeverLooksLikeTornTail(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func([]byte)
		want   string
	}{
		{"crc", func(frame []byte) { frame[len(frame)-1] ^= 1 }, "CRC32"},
		{"corrupt length", func(frame []byte) { binary.LittleEndian.PutUint32(frame[1:5], 1<<20) }, "header CRC32"},
		{"oversized payload", func(frame []byte) {
			binary.LittleEndian.PutUint32(frame[1:5], maxVectorBlobSize+1)
			binary.LittleEndian.PutUint32(frame[5:9], crc32.ChecksumIEEE(frame[:5]))
		}, "oversized"},
		{"invalid dimensions", func(frame []byte) {
			binary.LittleEndian.PutUint32(frame[len(frame)-8:], math.MaxUint32)
			sealUsearchDeltaFrame(frame, deltaRecordCommitted)
		}, "invalid dimension"},
		{"invalid float", func(frame []byte) {
			binary.LittleEndian.PutUint32(frame[len(frame)-4:], math.Float32bits(float32(math.NaN())))
			sealUsearchDeltaFrame(frame, deltaRecordCommitted)
		}, "NaN"},
	} {
		t.Run(test.name, func(t *testing.T) {
			config, backend := deltaTestConfig(t, USearchVectorOptions{})
			writer := deltaTestOpenWriter(t, config)
			deltaMust(t, writer.Insert(NewDocument("text")))
			deltaMust(t, writer.Close())
			frame := deltaTestFrame(deltaRecordCommitted, 1, deltaTestOp("one", deltaTestField, 1))
			test.mutate(frame)
			data := append([]byte(usearchDeltaHeader), frame...)
			data = append(data, deltaTestFrame(deltaRecordCommitted, 2, deltaTestOp("two", deltaTestField, 2))...)
			path := usearchDeltaPath(backend.root, 0)
			deltaMust(t, os.WriteFile(path, data, 0o600))
			_, readErr := OpenReader(config)
			_, writeErr := OpenWriter(config)
			for _, err := range []error{readErr, writeErr} {
				if err == nil || !strings.Contains(err.Error(), test.want) {
					t.Fatalf("expected corruption error containing %q, got %v", test.want, err)
				}
			}
			if !bytes.Equal(data, deltaTestFile(t, path)) {
				t.Fatal("loading a corrupt complete frame modified the log")
			}
		})
	}
}

func TestUSearchDeltaReplayStateMachine(t *testing.T) {
	one := deltaTestOp("one", deltaTestField, 1)
	prepare := deltaTestFrame(deltaRecordPrepare, 2, one)
	abort := encodeUsearchDeltaMarker(deltaRecordAbort, 2)
	commit := encodeUsearchDeltaMarker(deltaRecordCommit, 2)
	wrongCommit := encodeUsearchDeltaMarker(deltaRecordCommit, 3)
	for _, test := range []struct {
		name   string
		frames [][]byte
		last   uint64
	}{
		{"skips checkpointed records", [][]byte{deltaTestFrame(deltaRecordCommitted, 1, one), prepare, commit[:]}, 2},
		{"chunked prepare", [][]byte{prepare, deltaTestFrame(deltaRecordPrepare, 2, deltaTestOp("two", deltaTestField, 2)), commit[:]}, 2},
		{"abort permits reuse", [][]byte{prepare, abort[:], prepare, commit[:]}, 2},
		{"unmatched marker", [][]byte{prepare, wrongCommit[:]}, 0},
		{"second prepare", [][]byte{prepare, deltaTestFrame(deltaRecordPrepare, 3, one)}, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			data := append([]byte(usearchDeltaHeader), bytes.Join(test.frames, nil)...)
			replay, err := readUsearchDelta(bytes.NewReader(data), int64(len(data)), 1)
			if test.last == 0 {
				if err == nil {
					t.Fatal("invalid record sequence was accepted")
				}
				return
			}
			deltaMust(t, err)
			if replay.lastSeq != test.last || len(replay.committed) != 1 || replay.pending != nil ||
				replay.validOffset != int64(len(data)) {
				t.Fatalf("unexpected replay result: %+v", replay)
			}
		})
	}
}

func TestUSearchDeltaReadsAndMigratesGenerationZero(t *testing.T) {
	config, backend := deltaTestConfig(t, USearchVectorOptions{})
	writer := deltaTestOpenWriter(t, config.WithVectorBackend(nil))
	deltaMust(t, writer.Insert(NewDocument("one")))
	deltaMust(t, writer.Close())
	deltaMust(t, os.Mkdir(backend.root, 0o700))
	legacy := &usearchVectorIndex{api: backend.api, root: backend.root, options: backend.options,
		manifest: newUsearchManifest(), reverse: make(map[uint64]Identifier), indices: make(map[string]unsafe.Pointer)}
	deltaMust(t, legacy.ApplyVectorChanges([]VectorChange{deltaTestOp("one", deltaTestField, 1)}))
	deltaMust(t, legacy.Close())
	for _, path := range []string{usearchDeltaPath(backend.root, 6), usearchGenerationFieldPath(backend.root, "old", 9),
		filepath.Join(backend.root, ".bluge-usearch-orphan")} {
		deltaMust(t, os.WriteFile(path, []byte("orphan"), 0o600))
	}
	files := deltaTestFiles(t, backend.root)
	if manifest := files[filepath.Base(usearchManifestPath(backend.root))]; strings.Contains(manifest, "generation") {
		t.Fatalf("legacy manifest included generation: %s", manifest)
	}
	reader, err := OpenReader(config)
	deltaMust(t, err)
	deltaTestReaderHits(t, reader, deltaTestField, []float32{1}, "one")
	deltaMust(t, reader.Close())
	if !maps.Equal(files, deltaTestFiles(t, backend.root)) {
		t.Fatal("read-only legacy open modified files")
	}
	writer = deltaTestOpenWriter(t, config)
	if len(deltaTestFiles(t, backend.root)) != 2 {
		t.Fatal("writable open did not remove orphan files")
	}
	deltaMust(t, writer.Insert(deltaTestDoc("two", 2)))
	deltaMust(t, writer.CheckpointVectors())
	deltaTestCheckpointFiles(t, backend.root, 1, 1)
	deltaMust(t, writer.Close())
	reader, err = OpenReader(config)
	deltaMust(t, err)
	deltaTestReaderHits(t, reader, deltaTestField, []float32{2}, "two", "one")
	deltaMust(t, reader.Close())
}

func TestUSearchDeltaPendingRecovery(t *testing.T) {
	for _, test := range []struct {
		name      string
		operation string
		commit    bool
		wantDrift bool
	}{
		{name: "insert committed", operation: "insert", commit: true},
		{name: "insert rolled back", operation: "insert"},
		{name: "delete committed", operation: "delete", commit: true},
		{name: "delete rolled back", operation: "delete"},
		{name: "ambiguous update", operation: "update", commit: true, wantDrift: true},
		{name: "mixed probe results", operation: "mixed", commit: true, wantDrift: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			config, backend := deltaTestConfig(t, USearchVectorOptions{})
			writer := deltaTestOpenWriter(t, config)
			deltaMust(t, writer.InsertMany([]*Document{deltaTestDoc("base", 1), deltaTestDoc("keep", 9)}))
			u := deltaTestSidecar(writer)
			path := usearchDeltaPath(backend.root, 0)
			before := deltaTestFile(t, path)
			batch, ops := deltaTestPendingBatch(t, test.operation)
			prepare := deltaTestFrame(deltaRecordPrepare, 2, ops...)
			deltaMust(t, u.appendDelta(prepare))
			if test.commit {
				deltaMust(t, writer.chill.Batch(batch))
			}
			deltaMust(t, writer.Close())
			pending := deltaTestFile(t, path)
			reader, err := OpenReader(config)
			deltaMust(t, err)
			deltaMust(t, reader.Close())
			if !bytes.Equal(pending, deltaTestFile(t, path)) {
				t.Fatal("read-only open reconciled the pending batch")
			}
			writer, err = OpenWriter(config)
			if test.wantDrift {
				if !errors.Is(err, ErrVectorDrift) || !bytes.Equal(pending, deltaTestFile(t, path)) {
					t.Fatalf("ambiguous batch was altered or accepted: %v", err)
				}
				return
			}
			deltaMust(t, err)
			deltaTestAssertRecovery(t, writer, test.operation, test.commit)
			if test.commit {
				marker := encodeUsearchDeltaMarker(deltaRecordCommit, 2)
				if !bytes.Equal(append(pending, marker[:]...), deltaTestFile(t, path)) {
					t.Fatal("recovery did not append the expected commit marker")
				}
			} else if !bytes.Equal(before, deltaTestFile(t, path)) {
				t.Fatal("recovery did not truncate the prepare record")
			}
			deltaMust(t, writer.Close())
		})
	}
}

func deltaTestPendingBatch(t *testing.T, operation string) (*index.Batch, []VectorChange) {
	t.Helper()
	batch := NewBatch()
	var ops []VectorChange
	switch operation {
	case "insert", "mixed":
		batch.Insert(deltaTestDoc("new", 3).AddField(NewVectorField("new-field", []float32{1})))
		ops = []VectorChange{deltaTestOp("new", deltaTestField, 3),
			{ID: "new", Field: "new-field", Similarity: VectorCosine, Vector: []float32{1}}}
		if operation == "mixed" {
			ops = append(ops, deltaTestOp("missing", deltaTestField, 7))
		}
	case "delete":
		batch.Delete(Identifier("base"))
		ops = []VectorChange{{ID: "base", Delete: true}}
	case "update":
		batch.Update(Identifier("base"), deltaTestDoc("base", 3))
		ops = []VectorChange{{ID: "base", Delete: true}, deltaTestOp("base", deltaTestField, 3)}
	default:
		t.Fatalf("invalid recovery test operation: %q", operation)
	}
	return batch, ops
}

func deltaTestAssertRecovery(t *testing.T, writer *Writer, operation string, committed bool) {
	t.Helper()
	want := []Identifier{"base", "keep"}
	if committed && operation == "insert" {
		want = []Identifier{"base", "new", "keep"}
		if _, ok := writer.vector.(*vectorState).fields["new-field"]; !ok {
			t.Fatal("forward recovery did not refresh the coordinator schema")
		}
	} else if committed && operation == "delete" {
		want = []Identifier{"keep"}
	}
	reader, err := writer.Reader()
	deltaMust(t, err)
	deltaTestReaderHits(t, reader, deltaTestField, []float32{1}, want...)
	count, err := reader.Count()
	deltaMust(t, err)
	if count != uint64(len(want)) {
		t.Fatalf("text count %d does not match the recovered vector IDs %v", count, want)
	}
	ids := make([]string, 0, len(want))
	for _, id := range want {
		ids = append(ids, string(id))
	}
	found, err := reader.reader.DocNumbersByIDs(ids)
	deltaMust(t, err)
	if len(found) != len(ids) {
		t.Fatalf("text IDs %v do not match the recovered vector IDs %v", found, want)
	}
	deltaMust(t, reader.Close())
}

func TestUSearchDeltaCommitErrorLeavesMemoryUntouched(t *testing.T) {
	_, backend := deltaTestConfig(t, USearchVectorOptions{})
	u, err := openUSearchVectorIndex(backend.api, backend.root, backend.options)
	deltaMust(t, err)
	deltaMust(t, u.ApplyVectorChanges([]VectorChange{deltaTestOp("old", deltaTestField, 1)}))
	path := usearchDeltaPath(backend.root, 0)
	before := deltaTestFile(t, path)
	calls, next := backend.api.calls.Load(), u.manifest.NextKey
	changes := []VectorChange{{ID: "old", Delete: true}, deltaTestOp("new", "new-field", 2)}
	commitErr := errors.New("injected text commit error")
	if err := u.applyVectorBatch(changes, func() error {
		if len(deltaTestFile(t, path)) <= len(before) {
			t.Error("text commit ran before the prepare record was written")
		}
		return commitErr
	}); !errors.Is(err, commitErr) {
		t.Fatalf("expected original text commit error, got %v", err)
	}
	if backend.api.calls.Load() != calls || u.manifest.NextKey != next || len(u.manifest.Fields) != 1 ||
		len(u.indices) != 1 || len(u.reverse) != 1 || u.manifest.IDs["old"] == 0 ||
		!bytes.Equal(before, deltaTestFile(t, path)) {
		t.Fatal("failed text commit affected vector state")
	}
	deltaMust(t, u.applyVectorBatch(changes, func() error { return nil }))
	deltaMust(t, u.Close())
	u, err = openUSearchVectorIndexReadOnly(backend.api, backend.root, backend.options)
	deltaMust(t, err)
	hits, err := u.Search("new-field", []float32{2}, 10, nil)
	deltaMust(t, err)
	assertVectorIDs(t, hits, "new")
	deltaMust(t, u.Close())
}

func TestUSearchDeltaNativeErrorAfterCommitBreaksWriter(t *testing.T) {
	config, backend := deltaTestConfig(t, USearchVectorOptions{})
	writer := deltaTestOpenWriter(t, config)
	deltaMust(t, writer.Insert(deltaTestDoc("one", 1)))
	backend.api.addErr = true
	failure := writer.Insert(deltaTestDoc("two", 2))
	if failure == nil || deltaTestSidecar(writer).brokenErr != failure {
		t.Fatalf("expected broken sidecar after native error, got %v", failure)
	}
	_, searchErr := deltaTestSidecar(writer).Search(deltaTestField, []float32{1}, 1, nil)
	_, readerErr := writer.Reader()
	for _, err := range []error{searchErr, readerErr, writer.Insert(NewDocument("text")), writer.CheckpointVectors()} {
		if !errors.Is(err, failure) {
			t.Fatalf("operation did not return the recorded native error: %v", err)
		}
	}
	deltaMust(t, writer.Close())
	backend.api.addErr = false
	writer = deltaTestOpenWriter(t, config)
	reader, err := writer.Reader()
	deltaMust(t, err)
	deltaTestReaderHits(t, reader, deltaTestField, []float32{2}, "two", "one")
	deltaMust(t, reader.Close())
	deltaMust(t, writer.Close())
}

func TestUSearchDeltaConcurrentBatchReaderSearchAndCheckpoint(t *testing.T) {
	config, _ := deltaTestConfig(t, USearchVectorOptions{CheckpointMaxDeltaOps: 5})
	writer := deltaTestOpenWriter(t, config)
	deltaMust(t, writer.Insert(deltaTestDoc("seed", 0)))
	var workers sync.WaitGroup
	for _, operation := range []func(int) error{
		func(round int) error {
			batch := NewBatch()
			batch.Insert(deltaTestDoc(Identifier(fmt.Sprintf("doc-%d", round)), float32(round)+1))
			return writer.Batch(batch)
		},
		func(int) error {
			reader, err := writer.Reader()
			if err != nil {
				return err
			}
			_, searchErr := reader.VectorSearch(context.Background(), deltaTestField, []float32{1}, 3, nil)
			return errors.Join(searchErr, reader.Close())
		},
		func(int) error { return writer.CheckpointVectors() },
		func(int) error {
			_, err := deltaTestSidecar(writer).Search(deltaTestField, []float32{1}, 3, nil)
			return err
		},
	} {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for round := range 12 {
				if err := operation(round); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	workers.Wait()
	deltaMust(t, writer.Close())
	if _, err := writer.Reader(); !errors.Is(err, segment.ErrClosed) {
		t.Fatalf("closed writer Reader: got %v, want ErrClosed", err)
	}
}

func TestUSearchDeltaReviewRegressions(t *testing.T) {
	config, backend := deltaTestConfig(t, USearchVectorOptions{})
	writer := deltaTestOpenWriter(t, config)
	deltaMust(t, writer.Insert(deltaTestDoc("seed", 1, 0)))

	// Online validation must reject mismatched dimensions even if a later op for the same ID would overwrite it.
	badBatch := NewBatch()
	badBatch.Insert(deltaTestDoc("dup", 1, 2, 3))
	badBatch.Insert(deltaTestDoc("dup", 1, 0))
	if err := writer.Batch(badBatch); !errors.Is(err, ErrVectorInvalidDimension) {
		t.Fatalf("expected ErrVectorInvalidDimension before folding, got %v", err)
	}

	// Uncertain text persistence must leave Prepare intact and stop subsequent vector writes.
	u := deltaTestSidecar(writer)
	path := usearchDeltaPath(backend.root, 0)
	before := deltaTestFile(t, path)
	uncertain := fmt.Errorf("%w: disk full", index.ErrBatchPersistUncertain)
	err := u.applyVectorBatch([]VectorChange{deltaTestOp("later", deltaTestField, 0, 1)}, func() error { return uncertain })
	if !errors.Is(err, index.ErrBatchPersistUncertain) || u.brokenErr == nil {
		t.Fatalf("expected broken sidecar on uncertain persist, got %v", err)
	}
	if len(deltaTestFile(t, path)) <= len(before) {
		t.Fatal("uncertain persist truncated the Prepare record")
	}
	deltaMust(t, writer.Close())
}
