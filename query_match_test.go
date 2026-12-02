// Copyright (c) 2026 The Bluge Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0

package bluge

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"

	segment "github.com/fy0/bluge/segment"

	"github.com/fy0/bluge/search"
)

func TestMatchQueryBoostAppliedOnce(t *testing.T) {
	tmpIndexPath := createTmpIndexPath(t)
	defer cleanupTmpIndexPath(t, tmpIndexPath)

	config := DefaultConfig(tmpIndexPath)
	writer, err := OpenWriter(config)
	if err != nil {
		t.Fatal(err)
	}
	if err = writer.Insert(NewDocument("1").AddField(NewTextField("body", "alpha beta"))); err != nil {
		t.Fatal(err)
	}
	reader, err := writer.Reader()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()

	tests := []struct {
		name      string
		text      string
		operator  MatchQueryOperator
		fuzziness int
		minShould int
	}{
		{name: "single", text: "alpha", operator: MatchQueryOperatorOr},
		{name: "or", text: "alpha beta", operator: MatchQueryOperatorOr},
		{name: "and", text: "alpha beta", operator: MatchQueryOperatorAnd},
		{name: "fuzzy", text: "alpha beta", operator: MatchQueryOperatorOr, fuzziness: 1},
		{name: "minShould", text: "alpha beta gamma", operator: MatchQueryOperatorOr, minShould: 2},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			query := NewMatchQuery(test.text).SetField("body").SetOperator(test.operator).
				SetFuzziness(test.fuzziness).SetMinShould(test.minShould)
			base := matchQueryScore(t, reader, query.SetBoost(1))
			boosted := matchQueryScore(t, reader, query.SetBoost(3))
			if math.Abs(boosted-base*3) > 1e-12 {
				t.Fatalf("boosted score: got %v want %v", boosted, base*3)
			}
		})
	}
}

func TestMatchQueryMinShould(t *testing.T) {
	query := NewMatchQuery("alpha")
	if query.MinShould() != 0 || query.SetMinShould(2) != query || query.MinShould() != 2 {
		t.Fatalf("unexpected minimum: %d", query.MinShould())
	}

	writer, err := OpenWriter(InMemoryOnlyConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := writer.Close(); err != nil {
			t.Error(err)
		}
	})
	batch := NewBatch()
	batch.Insert(NewDocument("one").AddField(NewTextField("body", "alpha")))
	batch.Insert(NewDocument("two").AddField(NewTextField("body", "alpha beta")))
	batch.Insert(NewDocument("three").AddField(NewTextField("body", "alpha beta gamma")))
	if err := writer.Batch(batch); err != nil {
		t.Fatal(err)
	}
	reader, err := writer.Reader()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := reader.Close(); err != nil {
			t.Error(err)
		}
	})

	all := []string{"one", "three", "two"}
	tests := []struct {
		name      string
		text      string
		minShould int
		operator  MatchQueryOperator
		fuzziness int
		want      []string
	}{
		{name: "zero", text: "alpha beta gamma", want: all},
		{name: "negative", text: "alpha beta gamma", minShould: -2, want: all},
		{name: "one", text: "alpha beta gamma", minShould: 1, want: all},
		{name: "two", text: "alpha beta gamma", minShould: 2, want: []string{"three", "two"}},
		{name: "above single token", text: "alpha", minShould: 2},
		{name: "above multiple tokens", text: "alpha beta gamma", minShould: 4},
		{name: "and", text: "alpha beta gamma", minShould: 1, operator: MatchQueryOperatorAnd, want: []string{"three"}},
		{name: "fuzzy", text: "alphx betx gamma", minShould: 2, fuzziness: 1, want: []string{"three", "two"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			query := NewMatchQuery(test.text).SetField("body").SetOperator(test.operator).
				SetFuzziness(test.fuzziness).SetMinShould(test.minShould)
			if got := matchQueryIDs(t, reader, query); !slices.Equal(got, test.want) {
				t.Fatalf("matched IDs: got %v, want %v", got, test.want)
			}
		})
	}
}

func matchQueryIDs(t *testing.T, reader *Reader, query *MatchQuery) []string {
	t.Helper()
	iterator, err := reader.Search(context.Background(), NewTopNSearch(10, query))
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for {
		match, err := iterator.Next()
		if err != nil {
			t.Fatal(err)
		}
		if match == nil {
			break
		}
		if err := match.VisitStoredFields(func(field string, value []byte) bool {
			if field == _idField {
				ids = append(ids, string(value))
				return false
			}
			return true
		}); err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(ids)
	return ids
}

func TestMatchQueryValidatesOperatorBeforeSingleTermFastPath(t *testing.T) {
	tmpIndexPath := createTmpIndexPath(t)
	defer cleanupTmpIndexPath(t, tmpIndexPath)

	config := DefaultConfig(tmpIndexPath)
	writer, err := OpenWriter(config)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if err = writer.Insert(NewDocument("1").AddField(NewTextField("body", "alpha"))); err != nil {
		t.Fatal(err)
	}
	reader, err := writer.Reader()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()

	query := NewMatchQuery("alpha").SetField("body").SetOperator(MatchQueryOperator(99))
	_, err = reader.Search(context.Background(), NewTopNSearch(1, query))
	if err == nil || !strings.Contains(err.Error(), "unhandled operator 99") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestDefaultSimilarityCustomNormPersists(t *testing.T) {
	tmpIndexPath := createTmpIndexPath(t)
	defer cleanupTmpIndexPath(t, tmpIndexPath)

	config := DefaultConfig(tmpIndexPath)
	config.DefaultSimilarity = normEchoSimilarity{}
	writer, err := OpenWriter(config)
	if err != nil {
		t.Fatal(err)
	}
	if err = writer.Insert(NewDocument("1").AddField(NewTextField("body", "alpha beta"))); err != nil {
		t.Fatal(err)
	}
	if err = writer.Close(); err != nil {
		t.Fatal(err)
	}

	reader, err := OpenReader(config)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	iterator, err := reader.Search(context.Background(), NewTopNSearch(1,
		NewTermQuery("alpha").SetField("body")).ExplainScores())
	if err != nil {
		t.Fatal(err)
	}
	match, err := iterator.Next()
	if err != nil {
		t.Fatal(err)
	}
	if match == nil {
		t.Fatal("expected match")
	}
	if got, want := match.Score, 42.5; got != want {
		t.Fatalf("score from persisted custom norm: got %v want %v", got, want)
	}
	if match.Explanation == nil || match.Explanation.Value != 42.5 {
		t.Fatalf("unexpected explanation: %#v", match.Explanation)
	}
}

func matchQueryScore(t *testing.T, reader *Reader, query *MatchQuery) float64 {
	t.Helper()
	iterator, err := reader.Search(context.Background(), NewTopNSearch(1, query))
	if err != nil {
		t.Fatal(err)
	}
	match, err := iterator.Next()
	if err != nil {
		t.Fatal(err)
	}
	if match == nil {
		t.Fatal("expected match")
	}
	return match.Score
}

type normEchoSimilarity struct{}

func (normEchoSimilarity) ComputeNorm(int) float32 {
	return 42.5
}

func (normEchoSimilarity) Scorer(float64, segment.CollectionStats, segment.TermStats) search.Scorer {
	return normEchoScorer{}
}

type normEchoScorer struct{}

func (normEchoScorer) Score(_ int, norm float64) float64 {
	return norm
}

func (normEchoScorer) Explain(_ int, norm float64) *search.Explanation {
	return search.NewExplanation(norm, "persisted norm")
}

func TestMixedTermPositionsAcrossChunksPhraseHighlightAndRemerge(t *testing.T) {
	const (
		withoutPosCount = 1100 // > 1024 so chunk 0 has empty location stream
		withPosCount    = 50
	)
	dir := t.TempDir()
	cfg := DefaultConfig(dir)

	// Build a single merged segment whose chunk 0 has no term positions while
	// chunk 1 has term positions, reproducing enabling SearchTermPositions mid-stream.
	offline, err := OpenOfflineWriter(cfg, withoutPosCount, 10)
	if err != nil {
		t.Fatal(err)
	}
	for i := range withoutPosCount {
		doc := NewDocument(fmt.Sprintf("old-%04d", i)).
			AddField(NewTextField("content", "alpha beta"))
		if err := offline.Insert(doc); err != nil {
			t.Fatal(err)
		}
	}
	for i := range withPosCount {
		text := "alpha beta"
		if i == 25 {
			text = "alpha beta needle"
		}
		doc := NewDocument(fmt.Sprintf("new-%04d", i)).
			AddField(NewTextField("content", text).SearchTermPositions())
		if err := offline.Insert(doc); err != nil {
			t.Fatal(err)
		}
	}
	if err := offline.Close(); err != nil {
		t.Fatal(err)
	}

	verify := func(t *testing.T, reader *Reader, wantPhrase, wantTotal int) {
		t.Helper()
		phraseReq := NewAllMatches(NewMatchPhraseQuery("alpha beta").SetField("content"))
		phraseItr, err := reader.Search(context.Background(), phraseReq)
		if err != nil {
			t.Fatalf("MatchPhraseQuery failed: %v", err)
		}
		var phraseCount int
		for {
			match, err := phraseItr.Next()
			if err != nil {
				t.Fatalf("MatchPhraseQuery Next failed: %v", err)
			}
			if match == nil {
				break
			}
			phraseCount++
		}
		if phraseCount != wantPhrase {
			t.Fatalf("MatchPhraseQuery count = %d, want %d", phraseCount, wantPhrase)
		}

		// Force Advance across empty chunk 0 directly into chunk 1.
		advQuery := NewBooleanQuery().
			AddMust(NewTermQuery("needle").SetField("content")).
			AddMust(NewMatchPhraseQuery("alpha beta").SetField("content"))
		advItr, err := reader.Search(context.Background(), NewTopNSearch(5, advQuery).IncludeLocations())
		if err != nil {
			t.Fatalf("Advance MatchPhraseQuery failed: %v", err)
		}
		advMatch, err := advItr.Next()
		if err != nil || advMatch == nil {
			t.Fatalf("Advance MatchPhraseQuery match=%v err=%v", advMatch, err)
		}

		locReq := NewTopNSearch(wantTotal, NewMatchQuery("alpha").SetField("content")).IncludeLocations()
		locItr, err := reader.Search(context.Background(), locReq)
		if err != nil {
			t.Fatalf("IncludeLocations query failed: %v", err)
		}
		var total, withLocs int
		for {
			match, err := locItr.Next()
			if err != nil {
				t.Fatalf("IncludeLocations Next failed: %v", err)
			}
			if match == nil {
				break
			}
			total++
			if len(match.Locations["content"]["alpha"]) > 0 {
				withLocs++
			}
		}
		if total != wantTotal || withLocs != wantPhrase {
			t.Fatalf("IncludeLocations total=%d withLocs=%d, want %d/%d", total, withLocs, wantTotal, wantPhrase)
		}
	}

	reader, err := OpenReader(cfg.WithValidateSegmentCRC(true))
	if err != nil {
		t.Fatal(err)
	}
	if got := len(reader.reader.Segments()); got != 1 {
		_ = reader.Close()
		t.Fatalf("expected 1 merged mixed-location segment, got %d", got)
	}
	func() {
		defer func() { _ = reader.Close() }()
		verify(t, reader, withPosCount, withoutPosCount+withPosCount)
	}()

	// Delete docs in both chunks and force a subsequent segment merge to exercise
	// filtered iterators and inverted_merge reading the mixed-location segment.
	var asyncMu sync.Mutex
	var asyncErr error
	mergeCfg := DefaultConfig(dir).WithValidateSegmentCRC(true)
	mergeCfg.indexConfig.MergePlanOptions.MaxSegmentsPerTier = 1
	mergeCfg.indexConfig.MergePlanOptions.SegmentsPerMergeTask = 2
	mergeCfg.indexConfig.AsyncError = func(err error) {
		asyncMu.Lock()
		if asyncErr == nil {
			asyncErr = err
		}
		asyncMu.Unlock()
	}
	writer, err := OpenWriter(mergeCfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Delete(Identifier("old-0005")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Delete(Identifier("new-0005")); err != nil {
		t.Fatal(err)
	}
	// Check filtered reader before merge completes as well.
	preMergeReader, err := writer.Reader()
	if err != nil {
		t.Fatal(err)
	}
	verify(t, preMergeReader, withPosCount-1, withoutPosCount-1+withPosCount-1)
	if err := preMergeReader.Close(); err != nil {
		t.Fatal(err)
	}

	for i := range 3 {
		doc := NewDocument(fmt.Sprintf("extra-%02d", i)).
			AddField(NewTextField("content", "alpha beta").SearchTermPositions())
		if err := writer.Insert(doc); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if asyncErr != nil {
		t.Fatalf("background merge of mixed-location segment failed: %v", asyncErr)
	}

	reader, err = OpenReader(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	if got := len(reader.reader.Segments()); got != 1 {
		t.Fatalf("expected re-merged single segment, got %d", got)
	}
	verify(t, reader, withPosCount-1+3, withoutPosCount-1+withPosCount-1+3)
}
