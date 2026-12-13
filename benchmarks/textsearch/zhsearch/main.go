// Command zhsearch indexes Chinese text and searches for a ranked page.
package main

import (
	"context"
	"fmt"
	"log"
	"strings"

	"github.com/fy0/bluge"
	"github.com/fy0/bluge/analysis"
	"github.com/fy0/bluge/analysis/lang/cjk"
	"github.com/fy0/bluge/analysis/token"
	"github.com/fy0/bluge/analysis/tokenizer"
)

func note(id, title, body string) *bluge.Document {
	// Keep single characters for queries such as "离" as well as bigrams.
	a := &analysis.Analyzer{
		Tokenizer: tokenizer.NewUnicodeTokenizer(),
		TokenFilters: []analysis.TokenFilter{
			cjk.NewWidthFilter(), token.NewLowerCaseFilter(), cjk.NewBigramFilter(true),
		},
	}
	return bluge.NewDocument(id).
		AddField(bluge.NewTextField("title", title).WithAnalyzer(a)).
		AddField(bluge.NewTextField("body", body).WithAnalyzer(a))
}

func noteQuery(text string) bluge.Query {
	// Use bigrams for multi-character runs and retain isolated characters.
	a := cjk.Analyzer()
	var groups [][]string
	for _, word := range strings.Fields(text) {
		var terms []string
		for _, t := range a.Analyze([]byte(word)) {
			terms = append(terms, string(t.Term))
		}
		if len(terms) > 0 {
			groups = append(groups, terms)
		}
	}
	if len(groups) == 0 {
		return bluge.NewMatchNoneQuery()
	}
	// All keywords must match in the same field. A keyword needs at
	// least half of its terms, rounded up.
	inField := func(field string, boost float64) bluge.Query {
		var keywords []bluge.Query
		for _, terms := range groups {
			var clauses []bluge.Query
			for _, term := range terms {
				clauses = append(clauses, bluge.NewTermQuery(term).SetField(field).SetBoost(boost))
			}
			if len(clauses) == 1 {
				keywords = append(keywords, clauses[0])
			} else {
				keywords = append(keywords, bluge.NewBooleanQuery().
					AddShould(clauses...).SetMinShould((len(clauses)+1)/2))
			}
		}
		if len(keywords) == 1 {
			return keywords[0]
		}
		return bluge.NewBooleanQuery().AddMust(keywords...)
	}
	return bluge.NewBooleanQuery().AddShould(inField("title", 2), inField("body", 1)).SetMinShould(1)
}

func find(ctx context.Context, r *bluge.Reader, text string) (uint64, []string, error) {
	req := bluge.NewTopNSearch(10, noteQuery(text)).
		SortBy([]string{"-_score", "_id"}).WithStandardAggregations()
	it, err := r.Search(ctx, req)
	if err != nil {
		return 0, nil, err
	}
	var ids []string
	for {
		hit, err := it.Next()
		if err != nil {
			return 0, nil, err
		}
		if hit == nil {
			return it.Aggregations().Count(), ids, nil
		}
		err = hit.VisitStoredFields(func(field string, value []byte) bool {
			if field == "_id" {
				ids = append(ids, string(value))
				return false
			}
			return true
		})
		if err != nil {
			return 0, nil, err
		}
	}
}

func run() error {
	w, err := bluge.OpenWriter(bluge.InMemoryOnlyConfig())
	if err != nil {
		return err
	}
	defer w.Close()
	b := bluge.NewBatch()
	b.Insert(note("a", "人工智能", "TypeScript 语法剥离 tsstrip.wasm 集成"))
	b.Insert(note("b", "智能硬件", "人工智能推理"))
	if err := w.Batch(b); err != nil {
		return err
	}
	r, err := w.Reader()
	if err != nil {
		return err
	}
	defer r.Close()
	for _, text := range []string{"人工智能", "TypeScript 语法剥离", "离"} {
		total, ids, err := find(context.Background(), r, text)
		if err != nil {
			return err
		}
		fmt.Println(text, total, ids)
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
