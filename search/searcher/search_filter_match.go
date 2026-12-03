package searcher

import (
	"errors"
	"reflect"

	"github.com/fy0/bluge/search"
	"github.com/fy0/bluge/search/similarity"
	"github.com/fy0/bluge/segment"
)

var reflectStaticSizeFilterMatchSearcher = int(reflect.TypeOf(FilterMatchSearcher{}).Size())

// FilterMatchSearcher intersects a scoring searcher with a required, non-scoring searcher.
type FilterMatchSearcher struct {
	driver       search.Searcher
	lookup       search.Searcher
	currLookup   *search.DocumentMatch
	pool         *search.DocumentMatchPool
	filterDriven bool
	lookupDone   bool
	done         bool
}

func NewFilterMatchSearcher(primary, filter search.Searcher) *FilterMatchSearcher {
	return &FilterMatchSearcher{driver: primary, lookup: filter}
}

// NewFilterDrivenSearcher matches the filter, excludes mustNot, and scores only should matches.
func NewFilterDrivenSearcher(filter, should, mustNot search.Searcher, scorer search.CompositeScorer,
	options search.SearcherOptions) *FilterMatchSearcher {
	if mustNot != nil {
		filter = newBooleanSearcher(filter, nil, mustNot, similarity.NewCompositeSumScorer(), search.SearcherOptions{})
	}
	if should != nil {
		normalizeQuery([]search.Searcher{should})
		should = newBooleanSearcher(nil, should, nil, scorer, options)
	}
	return &FilterMatchSearcher{driver: filter, lookup: should, filterDriven: true, lookupDone: should == nil}
}

func (s *FilterMatchSearcher) Next(ctx *search.Context) (*search.DocumentMatch, error) {
	if s.done {
		return nil, nil
	}
	candidate, err := s.driver.Next(ctx)
	return s.match(ctx, candidate, err)
}

func (s *FilterMatchSearcher) Advance(ctx *search.Context, number uint64) (*search.DocumentMatch, error) {
	if s.done {
		return nil, nil
	}
	candidate, err := s.driver.Advance(ctx, number)
	return s.match(ctx, candidate, err)
}

func (s *FilterMatchSearcher) match(ctx *search.Context, candidate *search.DocumentMatch, err error) (*search.DocumentMatch, error) {
	s.pool = ctx.DocumentMatchPool
	for err == nil && candidate != nil {
		if err = s.advanceLookup(ctx, candidate.Number); err != nil {
			break
		}
		if s.currLookup != nil && s.currLookup.Number == candidate.Number {
			if s.filterDriven {
				s.pool.Put(candidate)
				candidate, s.currLookup = s.currLookup, nil
			}
			return candidate, nil
		}
		if s.filterDriven {
			candidate.Score = 0
			candidate.Explanation = nil
			candidate.FieldTermLocations = candidate.FieldTermLocations[:0]
			candidate.Locations = nil
			return candidate, nil
		}
		if s.lookupDone {
			break
		}
		s.pool.Put(candidate)
		candidate, err = s.driver.Advance(ctx, s.currLookup.Number)
	}
	s.pool.Put(candidate)
	s.finish()
	return nil, err
}

func (s *FilterMatchSearcher) advanceLookup(ctx *search.Context, number uint64) error {
	if s.lookupDone || (s.currLookup != nil && s.currLookup.Number >= number) {
		return nil
	}
	s.pool.Put(s.currLookup)
	var err error
	s.currLookup, err = s.lookup.Advance(ctx, number)
	s.lookupDone = s.currLookup == nil
	return err
}

func (s *FilterMatchSearcher) finish() {
	if s.currLookup != nil {
		s.pool.Put(s.currLookup)
		s.currLookup = nil
	}
	s.done = true
}

func (s *FilterMatchSearcher) scoringSearcher() search.Searcher {
	if s.filterDriven {
		return s.lookup
	}
	return s.driver
}

func (s *FilterMatchSearcher) QueryNormWeight() (float64, bool) {
	if primary, ok := s.scoringSearcher().(search.QueryNormSearcher); ok {
		return primary.QueryNormWeight()
	}
	return 0, false
}

func (s *FilterMatchSearcher) SetQueryNorm(norm float64) {
	if primary, ok := s.scoringSearcher().(search.QueryNormSearcher); ok {
		primary.SetQueryNorm(norm)
	}
}

func (s *FilterMatchSearcher) Optimize(kind string, ctx segment.OptimizableContext) (segment.OptimizableContext, error) {
	if s.lookup == nil && (kind == conjunctionUnadorned || kind == disjunctionUnadorned) {
		if optimizable, ok := s.driver.(segment.Optimizable); ok {
			return optimizable.Optimize(kind, ctx)
		}
	}
	return nil, nil
}

func (s *FilterMatchSearcher) Count() uint64 {
	if s.filterDriven {
		return s.driver.Count()
	}
	return min(s.driver.Count(), s.lookup.Count())
}

func (s *FilterMatchSearcher) Min() int {
	if s.filterDriven {
		return 0
	}
	return s.driver.Min()
}

func (s *FilterMatchSearcher) Size() int {
	size := reflectStaticSizeFilterMatchSearcher + sizeOfPtr + s.driver.Size()
	if s.lookup != nil {
		size += s.lookup.Size()
	}
	if s.currLookup != nil {
		size += s.currLookup.Size()
	}
	return size
}

func (s *FilterMatchSearcher) DocumentMatchPoolSize() int {
	size := 1 + s.driver.DocumentMatchPoolSize()
	if s.lookup != nil {
		size += 1 + s.lookup.DocumentMatchPoolSize()
	}
	return size
}

func (s *FilterMatchSearcher) Close() error {
	s.finish()
	if s.lookup == nil {
		return s.driver.Close()
	}
	return errors.Join(s.driver.Close(), s.lookup.Close())
}
