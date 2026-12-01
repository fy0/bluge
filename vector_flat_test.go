package bluge

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"testing"
	"time"
)

func TestFlatVectorTopKMatchesFullSort(t *testing.T) {
	const field = "embedding"
	const numRecords = 120
	flat := newFlatVectorIndex("")
	query := []float32{2}
	changes := make([]VectorChange, 0, numRecords)
	allowed := make(map[Identifier]struct{})
	for ordinal := range numRecords {
		id := Identifier(fmt.Sprintf("doc-%03d", ordinal))
		changes = append(changes, VectorChange{ID: id, Field: field, Vector: []float32{float32(ordinal % 4)}, Similarity: VectorDot})
		if ordinal%3 == 0 {
			allowed[id] = struct{}{}
		}
	}
	if err := flat.ApplyVectorChanges(changes); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		limit   int
		allowed map[Identifier]struct{}
	}{
		{name: "single", limit: 1},
		{name: "cutoff within a tie", limit: 35},
		{name: "equal to record count", limit: numRecords},
		{name: "above record count", limit: numRecords + 1},
		{name: "filter before ranking", limit: 12, allowed: allowed},
		{name: "above filtered count", limit: 45, allowed: allowed},
		{name: "empty filter", limit: 1, allowed: map[Identifier]struct{}{}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			want := fullSortFlatVectorHits(changes, query, test.limit, test.allowed)
			got, err := flat.SearchCandidates(field, query, test.limit, test.allowed)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("got %v, want %v", got, want)
			}
			if maxCap := min(test.limit, numRecords); cap(got) > maxCap {
				t.Fatalf("hit capacity: got %d, want at most %d", cap(got), maxCap)
			}
		})
	}
}

func fullSortFlatVectorHits(changes []VectorChange, query []float32, limit int, allowed map[Identifier]struct{}) []VectorHit {
	hits := make([]VectorHit, 0, len(changes))
	for _, change := range changes {
		if _, ok := allowed[change.ID]; allowed == nil || ok {
			hits = append(hits, VectorHit{ID: change.ID, Score: vectorScore(change.Similarity, query, change.Vector)})
		}
	}
	sort.SliceStable(hits, func(first, second int) bool {
		if hits[first].Score == hits[second].Score {
			return hits[first].ID < hits[second].ID
		}
		return hits[first].Score > hits[second].Score
	})
	return hits[:min(limit, len(hits))]
}

func TestFlatVectorTextOnlyMutationsDoNotRewriteSidecar(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vectors.sidecar")
	writer, err := OpenWriter(InMemoryOnlyConfig().WithVectorBackend(NewFlatVectorBackend(path)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := writer.Close(); err != nil {
			t.Error(err)
		}
	})
	text := NewDocument("text").AddField(NewTextField("body", "original"))
	batch := NewBatch()
	batch.Insert(text)
	batch.Insert(NewDocument("vector").AddField(NewVectorField("first", []float32{1})).
		AddField(NewVectorField("second", []float32{2})))
	if err := writer.Batch(batch); err != nil {
		t.Fatal(err)
	}
	flat := writer.vector.(*vectorState).index.(*flatVectorIndex)
	before := flat.SnapshotVectorIndex().(*flatVectorIndex)
	oldTime := time.Unix(1_600_000_000, 0)
	if err := os.Chtimes(path, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	updated := NewDocument("text").AddField(NewTextField("body", "updated"))
	if err := writer.Update(text.ID(), updated); err != nil {
		t.Fatal(err)
	}
	assertFlatVectorStateUnchanged(t, flat, before, path, info.ModTime())
	assertFlatVectorTextState(t, writer, 2, []string{"text"})

	if err := writer.Delete(text.ID()); err != nil {
		t.Fatal(err)
	}
	assertFlatVectorStateUnchanged(t, flat, before, path, info.ModTime())
	assertFlatVectorTextState(t, writer, 1, nil)
}

func assertFlatVectorStateUnchanged(t *testing.T, flat, before *flatVectorIndex, path string, modTime time.Time) {
	t.Helper()
	if reflect.ValueOf(flat.vectors).UnsafePointer() != reflect.ValueOf(before.vectors).UnsafePointer() ||
		reflect.ValueOf(flat.specs).UnsafePointer() != reflect.ValueOf(before.specs).UnsafePointer() {
		t.Fatal("text-only mutation replaced the flat vector maps")
	}
	for field, records := range before.vectors {
		if reflect.ValueOf(flat.vectors[field]).UnsafePointer() != reflect.ValueOf(records).UnsafePointer() {
			t.Fatalf("text-only mutation replaced vector records for %q", field)
		}
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(modTime) {
		t.Fatalf("sidecar was rewritten: modtime %v, want %v", info.ModTime(), modTime)
	}
}

func assertFlatVectorTextState(t *testing.T, writer *Writer, count uint64, updatedIDs []string) {
	t.Helper()
	reader, err := writer.Reader()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := reader.Close(); err != nil {
			t.Error(err)
		}
	}()
	got, err := reader.Count()
	if err != nil || got != count {
		t.Fatalf("text document count: got %d, want %d (error: %v)", got, count, err)
	}
	if ids := matchQueryIDs(t, reader, NewMatchQuery("updated").SetField("body")); !slices.Equal(ids, updatedIDs) {
		t.Fatalf("updated text IDs: got %v, want %v", ids, updatedIDs)
	}
}

func TestVectorChangesForBatchReplacesDocumentVectors(t *testing.T) {
	const currentID = "current"
	const priorID = "prior"
	const field = "embedding"
	vector := []float32{1, 2}
	doc := NewDocument(currentID).AddField(NewVectorField(field, vector))
	write := VectorChange{ID: currentID, Field: field, Vector: vector, Similarity: VectorCosine}
	deleteCurrent := VectorChange{ID: currentID, Delete: true}
	tests := []struct {
		name  string
		oldID Identifier
		want  []VectorChange
	}{
		{name: "same ID update", oldID: currentID, want: []VectorChange{deleteCurrent, write}},
		{name: "changed ID update", oldID: priorID, want: []VectorChange{{ID: priorID, Delete: true}, deleteCurrent, write}},
		{name: "insert", want: []VectorChange{deleteCurrent, write}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			batch := NewBatch()
			switch test.oldID {
			case "":
				batch.Insert(doc)
			case currentID:
				batch.Update(doc.ID(), doc)
			default:
				batch.Update(test.oldID, doc)
			}
			got, err := vectorChangesForBatch(batch)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("got %+v, want %+v", got, test.want)
			}
		})
	}
}
