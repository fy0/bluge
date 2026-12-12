package zhnotes

import "testing"

func TestDataset(t *testing.T) {
	docs, qs := BuildDataset()
	if len(docs) != 207 || len(qs) != 60 {
		t.Fatalf("got %d documents and %d queries", len(docs), len(qs))
	}
	known := make(map[string]bool)
	for _, d := range docs {
		if known[d.ID] || d.ID == "" || d.Title == "" || d.Content == "" {
			t.Fatalf("invalid or duplicate document %q", d.ID)
		}
		known[d.ID] = true
	}
	categories := make(map[string]int)
	seen := make(map[string]bool)
	for _, q := range qs {
		if seen[q.ID] || q.ID == "" || q.Text == "" || len(q.Rel) == 0 {
			t.Fatalf("invalid or duplicate query %q", q.ID)
		}
		seen[q.ID] = true
		categories[q.Category]++
		for id, grade := range q.Rel {
			if !known[id] || grade < 1 || grade > 2 {
				t.Fatalf("bad label %s -> %s (%d)", q.ID, id, grade)
			}
		}
	}
	for _, category := range []string{Cat1HardNeg, Cat2Classic, Cat3Modern, Cat4Short, Cat5Mixed} {
		if categories[category] != 12 {
			t.Errorf("%s: got %d queries", category, categories[category])
		}
	}
}
