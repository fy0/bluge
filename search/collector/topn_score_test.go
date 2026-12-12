package collector

import (
	"context"
	"fmt"
	"testing"

	"github.com/fy0/bluge/search"
	"github.com/fy0/bluge/search/aggregations"
	"github.com/fy0/bluge/segment"
)

// Use decreasing IDs so a late tie must displace an earlier hit.
type countingMatches struct {
	stubSearcher
	visits int
}

func (s *countingMatches) Next(ctx *search.Context) (*search.DocumentMatch, error) {
	d, err := s.stubSearcher.Next(ctx)
	if d != nil {
		d.SetReader(s)
	}
	return d, err
}

func (s *countingMatches) DocumentValueReader([]string) (segment.DocumentValueReader, error) {
	return s, nil
}

func (s *countingMatches) VisitStoredFields(uint64, segment.StoredFieldVisitor) error {
	panic("unexpected stored field access")
}

func (s *countingMatches) VisitDocumentValues(n uint64, visit segment.DocumentValueVisitor) error {
	s.visits++
	visit("_id", []byte(fmt.Sprintf("%03d", 100-n)))
	return nil
}

func TestScoreFirstPrunesOnlyStrictlyWorseHits(t *testing.T) {
	for _, size := range []int{2, 12} {
		for _, custom := range []bool{false, true} {
			s := &countingMatches{}
			s.matches = makeMatches(100, 1)
			for _, m := range s.matches[:size+1] {
				m.Score = 5
			}
			s.matches[99].Score = 5
			aggs := search.Aggregations{
				"count":     aggregations.CountMatches(),
				"max_score": aggregations.MaxStartingAt(search.DocumentScore(), 0),
				"duration":  aggregations.Duration(),
			}
			if custom {
				aggs["ids"] = aggregations.NewTermsAggregation(search.Field("_id"), 100)
			}
			c := NewTopNCollector(size, 0, search.ParseSortOrderStrings([]string{"-_score", "_id"}))
			hits, err := c.Collect(context.Background(), aggs, s)
			if err != nil {
				t.Fatal(err)
			}
			wantVisits := size + 2
			if custom {
				wantVisits = 100
				if got := len(hits.Aggregations().Buckets("ids")); got != 100 {
					t.Fatalf("got %d ID buckets", got)
				}
			}
			if s.visits != wantVisits {
				t.Fatalf("size=%d custom=%t visited %d, want %d", size, custom, s.visits, wantVisits)
			}
			if hits.Aggregations().Count() != 100 || hits.Aggregations().Metric("max_score") != 5 {
				t.Fatal("missing global stats")
			}
			for i := 0; i < size; i++ {
				hit, err := hits.Next()
				want := size + 2 - i
				if i == 0 {
					want = 100
				}
				if err != nil || hit == nil || int(hit.Number) != want || string(hit.SortValue[1]) != fmt.Sprintf("%03d", 100-want) {
					t.Fatalf("hit %d: got %v, %v, want %d", i, hit, err, want)
				}
			}
		}
	}
}
