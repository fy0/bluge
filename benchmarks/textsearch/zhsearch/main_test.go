package main

import (
	"context"
	"slices"
	"testing"

	"github.com/fy0/bluge"
	"github.com/fy0/bluge/benchmarks/textsearch/zhnotes"
	"github.com/fy0/bluge/index"
)

func openNotes(t *testing.T, b *index.Batch) *bluge.Reader {
	t.Helper()
	w, err := bluge.OpenWriter(bluge.InMemoryOnlyConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := w.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := w.Batch(b); err != nil {
		t.Fatal(err)
	}
	r, err := w.Reader()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Error(err)
		}
	})
	return r
}

func TestKeywordGroups(t *testing.T) {
	b := bluge.NewBatch()
	b.Insert(note("a", "人工智能", "TypeScript 语法剥离 tsstrip.wasm 集成"))
	b.Insert(note("b", "人工 智能", "两个分开的词"))
	b.Insert(note("c", "智能", "TypeScript"))
	b.Insert(note("d", "TypeScript", "语法剥离"))
	r := openNotes(t, b)
	for _, tc := range []struct {
		text string
		want []string
	}{
		{"人工智能", []string{"a", "b"}},
		{"人工 智能", []string{"a", "b"}},
		{"typescript 语法剥离", []string{"a"}},
		{"离", []string{"a", "d"}},
		{"  ！ ", nil},
	} {
		total, ids, err := find(context.Background(), r, tc.text)
		slices.Sort(ids)
		if err != nil || !slices.Equal(ids, tc.want) || total != uint64(len(tc.want)) {
			t.Fatalf("%q: count %d, IDs %v, err %v", tc.text, total, ids, err)
		}
	}
}

// Report relevance only on the original notes with human-readable labels.
// Avoid freezing a particular ranking as a correctness requirement.
func TestLabeledNotes(t *testing.T) {
	docs, queries := zhnotes.BuildDataset()
	b := bluge.NewBatch()
	for _, d := range docs {
		b.Insert(note(d.ID, d.Title, d.Content))
	}
	r := openNotes(t, b)
	var empty, first int
	var recall float64
	for _, q := range queries {
		total, ids, err := find(context.Background(), r, q.Text)
		if err != nil || uint64(len(ids)) != min(total, 10) {
			t.Fatalf("%s: total %d, IDs %v, err %v", q.ID, total, ids, err)
		}
		if total == 0 {
			empty++
		} else if q.Rel[ids[0]] > 0 {
			first++
		}
		matched := 0
		for id, grade := range q.Rel {
			if grade > 0 && slices.Contains(ids, id) {
				matched++
			}
		}
		recall += float64(matched) / float64(len(q.Rel))
	}
	t.Logf("queries=%d empty=%d relevant_first=%d mean_recall@10=%.4f",
		len(queries), empty, first, recall/float64(len(queries)))
}
