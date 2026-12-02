package bluge

import (
	"fmt"
	"slices"
	"sort"
	"testing"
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
	if err := flat.applyVectorBatch(changes, func() error { return nil }); err != nil {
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
