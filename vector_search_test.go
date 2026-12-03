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
	"errors"
	"math"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fy0/bluge/search"
)

func TestVectorSearchRequestAndHybridSearch(t *testing.T) {
	config := InMemoryOnlyConfig().WithVectorBackend(NewEmbeddedUSearchVectorBackend().WithFlatThreshold(math.MaxInt))
	writer, err := OpenWriter(config)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()

	documents := []*Document{
		NewDocument("red").
			AddField(NewTextField("body", "red apple")).
			AddField(NewKeywordField("kind", "fruit")).
			AddField(NewVectorField("embedding", []float32{1, 0})),
		NewDocument("green").
			AddField(NewTextField("body", "green apple")).
			AddField(NewKeywordField("kind", "fruit")).
			AddField(NewVectorField("embedding", []float32{0.8, 0.2})),
		NewDocument("blue").
			AddField(NewTextField("body", "blue car")).
			AddField(NewKeywordField("kind", "vehicle")).
			AddField(NewVectorField("embedding", []float32{0, 1})),
	}
	for _, document := range documents {
		if err := writer.Insert(document); err != nil {
			t.Fatal(err)
		}
	}

	reader, err := writer.Reader()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()

	vectorRequest := NewVectorSearchRequest("embedding", []float32{1, 0}).
		SetK(2).
		SetFilter(NewTermQuery("fruit").SetField("kind"))
	vectorHits, err := reader.SearchVectorRequest(context.Background(), vectorRequest)
	if err != nil {
		t.Fatal(err)
	}
	assertVectorIDs(t, vectorHits, "red", "green")

	hybrid := NewHybridSearchRequest(
		NewMatchQuery("apple").SetField("body"),
		NewVectorSearchRequest("embedding", []float32{0, 1}),
	).SetK(3).
		SetFilter(NewTermQuery("fruit").SetField("kind")).
		SetFusion(HybridFusionRRF).
		SetTextCandidates(2).
		SetVectorCandidates(2)
	hybridHits, err := reader.HybridSearch(context.Background(), hybrid)
	if err != nil {
		t.Fatal(err)
	}
	if len(hybridHits) != 2 {
		t.Fatalf("got %d hybrid hits, expected 2: %v", len(hybridHits), hybridHits)
	}
	if hybridHits[0].ID != "green" || hybridHits[1].ID != "red" {
		t.Fatalf("unexpected hybrid order: %v", hybridHits)
	}
	for _, hit := range hybridHits {
		if hit.TextRank == 0 || hit.VectorRank == 0 {
			t.Fatalf("expected both branch ranks in hybrid hit: %+v", hit)
		}
	}
	testHybridConcurrentFilter(t, reader.HybridSearch, "embedding")
}

type hybridTestSearch func(context.Context, *HybridSearchRequest) ([]HybridHit, error)

func testHybridConcurrentFilter(t *testing.T, run hybridTestSearch, field string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	text := NewMatchQuery("apple").SetField("body")
	vector := NewVectorSearchRequest(field, []float32{0, 1})
	vectorOnly, err := run(ctx, NewHybridSearchRequest(nil, vector).SetK(1))
	if err != nil || len(vectorOnly) != 1 || vectorOnly[0].VectorRank != 1 || vectorOnly[0].TextRank != 0 {
		t.Fatalf("unexpected vector-only hybrid hits: %+v, err: %v", vectorOnly, err)
	}
	baseline, err := run(ctx, NewHybridSearchRequest(text, nil))
	if err != nil {
		t.Fatal(err)
	}
	textScores := make(map[Identifier]float64, len(baseline))
	for _, hit := range baseline {
		textScores[hit.ID] = hit.TextScore
	}
	filter := NewTermsQuery("_id", batch3Terms("red")...)
	var opened atomic.Int32
	both := make(chan struct{})
	probe := filterQueryFunc(func(reader search.Reader, options search.SearcherOptions) (search.Searcher, error) {
		if opened.Add(1) == 2 {
			close(both)
		}
		select {
		case <-both:
			return filter.Searcher(reader, options)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	request := NewHybridSearchRequest(text, vector).SetFilter(probe)
	hits, err := run(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].ID != "red" || hits[0].TextRank != 1 || hits[0].VectorRank != 1 ||
		hits[0].TextScore != textScores["red"] || opened.Load() != 2 {
		t.Fatalf("unexpected concurrent hybrid hits: %+v", hits)
	}
	testHybridBranchErrors(t, run, text, vector)
}

func testHybridBranchErrors(t *testing.T, run hybridTestSearch, text Query, vector *VectorSearchRequest) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	textErr := errors.New("text branch failed")
	badText := filterQueryFunc(func(search.Reader, search.SearcherOptions) (search.Searcher, error) {
		return nil, textErr
	})
	if _, err := run(ctx, NewHybridSearchRequest(badText, vector)); !errors.Is(err, textErr) {
		t.Fatalf("text error = %v, want %v", err, textErr)
	}
	badVector := NewVectorSearchRequest("", []float32{0, 1})
	if _, err := run(ctx, NewHybridSearchRequest(text, badVector)); !errors.Is(err, ErrVectorInvalidRequest) {
		t.Fatalf("vector error = %v, want %v", err, ErrVectorInvalidRequest)
	}

	started := make(chan struct{}, 2)
	blockingFilter := filterQueryFunc(func(reader search.Reader, options search.SearcherOptions) (search.Searcher, error) {
		started <- struct{}{}
		<-ctx.Done()
		return NewMatchAllQuery().Searcher(reader, options)
	})
	result := make(chan error, 1)
	go func() {
		_, err := run(ctx, NewHybridSearchRequest(text, vector).SetFilter(blockingFilter))
		result <- err
	}()
	for range 2 {
		select {
		case <-started:
		case <-ctx.Done():
			<-result
			t.Fatal("both branches did not start before cancellation")
		}
	}
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("hybrid cancellation error = %v", err)
	}
}

func TestSearchRequestValidation(t *testing.T) {
	config := InMemoryOnlyConfig().WithVectorBackend(NewEmbeddedUSearchVectorBackend().WithFlatThreshold(math.MaxInt))
	writer, err := OpenWriter(config)
	if err != nil {
		t.Fatal(err)
	}
	reader, err := writer.Reader()
	if err != nil {
		_ = writer.Close()
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()

	_, err = reader.SearchVectorRequest(context.Background(), &VectorSearchRequest{K: 1})
	if !errors.Is(err, ErrVectorInvalidRequest) {
		t.Fatalf("expected vector request validation error, got %v", err)
	}
	_, err = reader.HybridSearch(context.Background(), &HybridSearchRequest{K: 1})
	if !errors.Is(err, ErrHybridInvalidRequest) {
		t.Fatalf("expected hybrid request validation error, got %v", err)
	}
}
