// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package main

import (
	"context"
	"slices"
	"testing"

	"github.com/fy0/bluge"
	"github.com/fy0/bluge/analysis/analyzer"
	"github.com/fy0/bluge/analysis/lang/cjk"
	"github.com/fy0/bluge/analysis/lang/en"
)

// Keep an unstemmed field for literal word sequences and a separate field
// for English morphology. Identifiers bypass text analysis entirely.
func TestEnglishFields(t *testing.T) {
	english, standard := en.NewAnalyzer(), analyzer.NewStandardAnalyzer()
	b := bluge.NewBatch()
	add := func(id, text, release string) {
		b.Insert(bluge.NewDocument(id).
			AddField(bluge.NewTextField("prose", text).WithAnalyzer(english)).
			AddField(bluge.NewTextField("quote", text).WithAnalyzer(standard).SearchTermPositions()).
			AddField(bluge.NewKeywordField("release", release)))
	}
	add("a", "The quick brown fox is running", "Go-v1.2.3")
	add("b", "The quick and brown fox sleeps", "go-v1.2.3")
	r := openNotes(t, b)
	prose := func(text string) *bluge.MatchQuery {
		return bluge.NewMatchQuery(text).SetField("prose").SetAnalyzer(english)
	}
	quote := func(text string) *bluge.MatchQuery {
		return bluge.NewMatchQuery(text).SetField("quote").SetAnalyzer(standard)
	}
	for _, tc := range []struct {
		name string
		q    bluge.Query
		want []string
	}{
		{"stem", prose("run"), []string{"a"}},
		{"stop words", prose("the and"), nil},
		{"no stemming", quote("run"), nil},
		{"lower case", quote("RUNNING"), []string{"a"}},
		{"all terms", quote("quick brown").SetOperator(bluge.MatchQueryOperatorAnd), []string{"a", "b"}},
		{"two of three", quote("quick brown running").SetMinShould(2), []string{"a", "b"}},
		{"phrase", bluge.NewMatchPhraseQuery("quick brown").SetField("quote").SetAnalyzer(standard), []string{"a"}},
		{"keyword", bluge.NewTermQuery("Go-v1.2.3").SetField("release"), []string{"a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := bluge.NewTopNSearch(10, tc.q).SortBy([]string{"-_score", "_id"}).WithStandardAggregations()
			it, err := r.Search(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for {
				hit, err := it.Next()
				if err != nil {
					t.Fatal(err)
				}
				if hit == nil {
					break
				}
				ids = append(ids, string(hit.SortValue[1]))
			}
			slices.Sort(ids)
			if !it.Aggregations().CountIsExact() || it.Aggregations().Count() != uint64(len(tc.want)) || !slices.Equal(ids, tc.want) {
				t.Fatalf("got %v, want %v", ids, tc.want)
			}
		})
	}
}

func TestMixedPhraseField(t *testing.T) {
	a := cjk.Analyzer()
	b := bluge.NewBatch()
	for id, text := range map[string]string{
		"a": "语法剥离 TypeScript",
		"b": "语法剥离 使用 TypeScript",
		"c": "TypeScript 语法剥离",
	} {
		b.Insert(bluge.NewDocument(id).AddField(
			bluge.NewTextField("phrase", text).WithAnalyzer(a).SearchTermPositions()))
	}
	r := openNotes(t, b)
	q := bluge.NewMatchPhraseQuery("语法剥离 typescript").SetField("phrase").SetAnalyzer(a)
	req := bluge.NewTopNSearch(10, q).SortBy([]string{"-_score", "_id"}).WithStandardAggregations()
	it, err := r.Search(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	hit, err := it.Next()
	if err != nil || hit == nil || string(hit.SortValue[1]) != "a" || it.Aggregations().Count() != 1 {
		t.Fatalf("expected only a, got %+v, err %v", hit, err)
	}
}
