package bluge

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"testing"

	"github.com/fy0/bluge/search"
	"github.com/fy0/bluge/search/searcher"
	"github.com/fy0/bluge/search/similarity"
)

type filterQueryFunc func(search.Reader, search.SearcherOptions) (search.Searcher, error)

func (fn filterQueryFunc) Searcher(reader search.Reader, options search.SearcherOptions) (search.Searcher, error) {
	return fn(reader, options)
}

func batch3Terms(terms ...string) []string {
	for index := 0; index < 2048; index++ {
		terms = append(terms, "absent-"+strconv.Itoa(index))
	}
	return terms
}

func openFilterTestReader(t *testing.T, sim search.Similarity) *Reader {
	t.Helper()
	config := InMemoryOnlyConfig()
	config.DefaultSimilarity = sim
	writer, err := OpenWriter(config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	batch := NewBatch()
	for _, doc := range []struct{ id, body, group, source string }{
		{"alpha", "apple apple", "keep", "one"},
		{"bravo", "apple banana", "keep", "two"},
		{"charlie", "apple banana pear", "drop", "two"},
		{"delta", "banana pear", "keep", "three"},
		{"echo", "apple banana pear", "keep", "three"},
		{"foxtrot", "banana", "drop", "four"},
	} {
		document := NewDocument(doc.id).
			AddField(NewTextField("body", doc.body).SearchTermPositions()).
			AddField(NewKeywordField("group", doc.group).SearchTermPositions()).
			AddField(NewKeywordField("source", doc.source))
		batch.Update(document.ID(), document)
	}
	if err := writer.Batch(batch); err != nil {
		t.Fatal(err)
	}
	reader, err := writer.Reader()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	return reader
}

func collectFilterTestHits(t *testing.T, reader *Reader, request SearchRequest) map[string]*search.DocumentMatch {
	t.Helper()
	iterator, err := reader.Search(context.Background(), request)
	if err != nil {
		t.Fatal(err)
	}
	hits := make(map[string]*search.DocumentMatch)
	for {
		match, err := iterator.Next()
		if err != nil {
			t.Fatal(err)
		}
		if match == nil {
			return hits
		}
		ids, err := reader.reader.DocumentIDs([]uint64{match.Number})
		if err != nil {
			t.Fatal(err)
		}
		hits[ids[0]] = match
	}
}

func requireFilterTestIDs(t *testing.T, hits map[string]*search.DocumentMatch, expected ...string) {
	t.Helper()
	ids := make([]string, 0, len(hits))
	for id := range hits {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	if !slices.Equal(ids, expected) {
		t.Fatalf("IDs = %v, want %v", ids, expected)
	}
}

func requireSameFilterScore(t *testing.T, actual, expected *search.DocumentMatch) {
	t.Helper()
	if actual.Score != expected.Score || !reflect.DeepEqual(actual.Explanation, expected.Explanation) ||
		!reflect.DeepEqual(actual.FieldTermLocations, expected.FieldTermLocations) {
		t.Fatalf("doc %d: got score %v, explain %v, locations %v; want %v, %v, %v", actual.Number,
			actual.Score, actual.Explanation, actual.FieldTermLocations, expected.Score, expected.Explanation, expected.FieldTermLocations)
	}
}

func TestBooleanFilterPreservesScoring(t *testing.T) {
	for _, test := range []struct {
		name string
		sim  search.Similarity
	}{
		{"BM25", similarity.NewBM25Similarity()},
		{"query-normalization", similarity.NewBleveBM25Similarity()},
	} {
		t.Run(test.name, func(t *testing.T) {
			reader := openFilterTestReader(t, test.sim)
			apple := NewTermQuery("apple").SetField("body").SetBoost(2)
			banana := NewTermQuery("banana").SetField("body").SetBoost(3)
			pear := NewTermQuery("pear").SetField("body")
			excluded := NewTermQuery("alpha").SetField("_id")
			primary := func() *BooleanQuery {
				return NewBooleanQuery().AddMust(apple).AddShould(banana).AddMustNot(excluded).SetBoost(4)
			}
			collect := func(query Query) map[string]*search.DocumentMatch {
				return collectFilterTestHits(t, reader, NewAllMatches(query).ExplainScores().IncludeLocations())
			}
			outer := func(query Query) Query { return NewBooleanQuery().AddMust(query).AddShould(pear) }
			baseline := collect(outer(primary()))
			requireFilterTestIDs(t, baseline, "bravo", "charlie", "echo")
			all := collect(outer(primary().AddFilter(NewMatchAllQuery())))
			requireFilterTestIDs(t, all, "bravo", "charlie", "echo")
			for id, match := range all {
				if match.Score <= 0 || len(match.FieldTermLocations) == 0 || match.Explanation == nil {
					t.Fatalf("missing scoring metadata: %+v", match)
				}
				requireSameFilterScore(t, match, baseline[id])
			}
			keep := NewTermQuery("keep").SetField("group").SetBoost(100)
			subset := collect(outer(primary().AddFilter(keep)))
			requireFilterTestIDs(t, subset, "bravo", "echo")
			for id, match := range subset {
				requireSameFilterScore(t, match, baseline[id])
			}
		})
	}
}

func TestBooleanFilterDrivesOptionalShouldAndExclusions(t *testing.T) {
	reader := openFilterTestReader(t, similarity.NewBleveBM25Similarity())
	keep := NewTermQuery("keep").SetField("group")
	banana := NewTermQuery("banana").SetField("body").SetBoost(2)
	pear := NewTermQuery("pear").SetField("body").SetBoost(3)
	excluded := NewTermQuery("three").SetField("source")
	collect := func(query Query) map[string]*search.DocumentMatch {
		return collectFilterTestHits(t, reader, NewAllMatches(query).ExplainScores().IncludeLocations())
	}
	baseline := collect(NewBooleanQuery().AddShould(banana, pear).SetBoost(5))
	for _, test := range []struct {
		name  string
		query *BooleanQuery
		ids   []string
		zeros []string
	}{
		{"filter only", NewBooleanQuery().AddFilter(keep), []string{"alpha", "bravo", "delta", "echo"},
			[]string{"alpha", "bravo", "delta", "echo"}},
		{"filter and must not", NewBooleanQuery().AddFilter(keep).AddMustNot(excluded), []string{"alpha", "bravo"},
			[]string{"alpha", "bravo"}},
		{"optional should", NewBooleanQuery().AddFilter(keep).AddShould(banana, pear).SetBoost(5),
			[]string{"alpha", "bravo", "delta", "echo"}, []string{"alpha"}},
		{"optional should and must not", NewBooleanQuery().AddFilter(keep).AddShould(banana, pear).AddMustNot(excluded).SetBoost(5),
			[]string{"alpha", "bravo"}, []string{"alpha"}},
		{"required should", NewBooleanQuery().AddFilter(keep).AddShould(banana, pear).SetMinShould(1).SetBoost(5),
			[]string{"bravo", "delta", "echo"}, nil},
		{"two required shoulds", NewBooleanQuery().AddFilter(keep).AddShould(banana, pear).SetMinShould(2).SetBoost(5),
			[]string{"delta", "echo"}, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			hits := collect(test.query)
			requireFilterTestIDs(t, hits, test.ids...)
			for id, hit := range hits {
				if slices.Contains(test.zeros, id) {
					if hit.Score != 0 || hit.Explanation != nil || len(hit.FieldTermLocations) != 0 {
						t.Fatalf("filter-only hit has scoring metadata: %+v", hit)
					}
				} else {
					requireSameFilterScore(t, hit, baseline[id])
				}
			}
		})
	}
}

func TestBooleanFilterValidationAndMatchNone(t *testing.T) {
	reader := openFilterTestReader(t, similarity.NewBM25Similarity())
	empty := NewTermsQuery("source")
	query := NewBooleanQuery().AddFilter(empty)
	if err := query.Validate(); err != nil || len(query.Filters()) != 1 || query.Filters()[0] != empty {
		t.Fatalf("invalid filter-only query: %v", err)
	}
	if err := NewBooleanQuery().AddFilter(NewBooleanQuery()).Validate(); err == nil {
		t.Fatal("invalid filter passed validation")
	}
	query.AddFilter(NewMatchAllQuery()).AddMust(filterQueryFunc(func(search.Reader, search.SearcherOptions) (search.Searcher, error) {
		return nil, errors.New("primary searcher should not be opened")
	}))
	requireFilterTestIDs(t, collectFilterTestHits(t, reader, NewAllMatches(query)))
	keep := NewTermQuery("keep").SetField("group")
	requireFilterTestIDs(t, collectFilterTestHits(t, reader, NewAllMatches(NewBooleanQuery().AddMust(NewMatchNoneQuery()).AddFilter(keep))))
	requireFilterTestIDs(t, collectFilterTestHits(t, reader,
		NewAllMatches(NewBooleanQuery().AddShould(NewMatchNoneQuery()).SetMinShould(1).AddFilter(keep))))
}

func TestTermsQueryAndUnadornedFilters(t *testing.T) {
	reader := openFilterTestReader(t, similarity.NewBM25Similarity())
	ctx := context.Background()
	options := searchOptionsFromConfig(reader.config, SearchOptions{Score: "none"})
	terms := batch3Terms("two", "three")
	large := NewTermsQuery("source", terms...)
	requireFilterTestIDs(t, collectFilterTestHits(t, reader, NewAllMatches(large)), "bravo", "charlie", "delta", "echo")
	booleanUnion := NewBooleanQuery()
	for _, term := range terms {
		booleanUnion.AddShould(NewTermQuery(term).SetField("source"))
	}
	keep := NewBooleanQuery().AddFilter(NewTermQuery("keep").SetField("group"))
	nested := NewBooleanQuery().AddFilter(NewBooleanQuery().AddFilter(booleanUnion), keep)
	conjunction := filterQueryFunc(func(reader search.Reader, options search.SearcherOptions) (search.Searcher, error) {
		return nested.filters.conjunction(reader, options, true)
	})
	for _, query := range []Query{large, booleanUnion, conjunction} {
		child, err := query.Searcher(reader.reader, options)
		if err != nil {
			t.Fatal(err)
		}
		_, unadorned := child.(*searcher.TermSearcher)
		_ = child.Close()
		if !unadorned {
			t.Fatalf("unadorned query %T built %T", query, child)
		}
	}
	for _, test := range []struct {
		query Query
		ids   []string
	}{
		{NewTermsQuery("source"), nil},
		{NewTermsQuery("source", "one"), []string{"alpha"}},
		{large, []string{"bravo", "charlie", "delta", "echo"}},
		{NewBooleanQuery().AddFilter(large, keep), []string{"bravo", "delta", "echo"}},
		{nested, []string{"bravo", "delta", "echo"}},
	} {
		hits := collectFilterTestHits(t, reader, NewAllMatches(test.query).SetScore("none"))
		requireFilterTestIDs(t, hits, test.ids...)
		for _, hit := range hits {
			if hit.Score != 0 {
				t.Fatalf("unadorned query scored doc %d: %v", hit.Number, hit.Score)
			}
		}
		numbers, err := reader.vectorFilterDocumentNumbers(ctx, test.query)
		if err != nil {
			t.Fatal(err)
		}
		ids, err := reader.reader.DocumentIDs(numbers)
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(ids)
		if !slices.Equal(ids, test.ids) {
			t.Fatalf("vector filter IDs = %v, want %v", ids, test.ids)
		}
	}
	probe := filterQueryFunc(func(reader search.Reader, options search.SearcherOptions) (search.Searcher, error) {
		if options.Score != "none" || options.Explain || options.IncludeTermVectors {
			return nil, errors.New("expected unadorned filter options")
		}
		return large.Searcher(reader, options)
	})
	if _, err := reader.vectorFilterDocumentNumbers(ctx, probe); err != nil {
		t.Fatal(err)
	}
	required := NewBooleanQuery().AddMust(NewTermQuery("keep").SetField("group")).
		AddShould(NewTermQuery("three").SetField("source"), NewTermQuery("four").SetField("source")).SetMinShould(1)
	requireFilterTestIDs(t, collectFilterTestHits(t, reader, NewAllMatches(NewBooleanQuery().AddFilter(required))), "delta", "echo")
}
