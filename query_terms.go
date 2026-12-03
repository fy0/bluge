package bluge

import (
	"github.com/fy0/bluge/search"
	"github.com/fy0/bluge/search/searcher"
	"github.com/fy0/bluge/search/similarity"
)

// TermsQuery matches documents containing any of a set of exact terms.
type TermsQuery struct {
	field  string
	terms  []string
	boost  *boost
	scorer search.Scorer
}

func NewTermsQuery(field string, terms ...string) *TermsQuery {
	return &TermsQuery{field: field, terms: terms}
}

func (q *TermsQuery) SetField(field string) *TermsQuery {
	q.field = field
	return q
}

func (q *TermsQuery) Field() string {
	return q.field
}

func (q *TermsQuery) Terms() []string {
	return q.terms
}

func (q *TermsQuery) SetBoost(value float64) *TermsQuery {
	boostVal := boost(value)
	q.boost = &boostVal
	return q
}

func (q *TermsQuery) Boost() float64 {
	return q.boost.Value()
}

func (q *TermsQuery) SetScorer(scorer search.Scorer) *TermsQuery {
	q.scorer = scorer
	return q
}

func (q *TermsQuery) Searcher(reader search.Reader, options search.SearcherOptions) (search.Searcher, error) {
	field := q.field
	if field == "" {
		field = options.DefaultSearchField
	}
	switch len(q.terms) {
	case 0:
		return searcher.NewMatchNoneSearcher(reader, options)
	case 1:
		return searcher.NewTermSearcher(reader, q.terms[0], field, q.boost.Value(), q.scorer, options)
	default:
		return searcher.NewMultiTermSearcher(reader, q.terms, field, q.boost.Value(), q.scorer,
			similarity.NewCompositeSumScorer(), options, false)
	}
}
