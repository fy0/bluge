package main

import (
	"fmt"
	"strings"

	"github.com/blevesearch/bleve/v2"
	_ "github.com/blevesearch/bleve/v2/analysis/analyzer/custom"
	_ "github.com/blevesearch/bleve/v2/analysis/tokenizer/whitespace"
	"github.com/fy0/bluge"
	"github.com/fy0/bluge/analysis"
	"github.com/fy0/bluge/analysis/tokenizer"
)

// Generate identical pre-tokenized fields for both engines. Vary frequency
// and length independently so the top scores are not all tied.
func field(i int) string {
	s := strings.Repeat("文档 ", 1+i%13)
	if i%2 == 0 {
		s += strings.Repeat("人工 ", 1+i%7)
	}
	if i%3 == 0 {
		s += "智能 "
	}
	if i%5 == 0 {
		s += "wasm "
	}
	if i%997 == 0 {
		s += "稀有 "
	}
	return s
}

func build(cfg bluge.Config, path string, docs, batch int) {
	m := bleve.NewIndexMapping()
	m.ScoringModel = "bm25"
	m.DefaultAnalyzer = "tokens"
	check(m.AddCustomAnalyzer("tokens", map[string]interface{}{"type": "custom", "tokenizer": "whitespace"}))
	m.DefaultMapping = bleve.NewDocumentStaticMapping()
	for _, name := range []string{"title", "body"} {
		f := bleve.NewTextFieldMapping()
		f.Store, f.IncludeTermVectors, f.IncludeInAll, f.DocValues = false, false, false, false
		f.Analyzer = "tokens"
		m.DefaultMapping.AddFieldMappingsAt(name, f)
	}
	bv, err := bleve.NewUsing(path, m, "scorch", "boltdb", nil)
	check(err)
	w, err := bluge.OpenWriter(cfg)
	check(err)
	a := &analysis.Analyzer{Tokenizer: tokenizer.NewWhitespaceTokenizer()}
	for start := 0; start < docs; start += batch {
		b, v := bluge.NewBatch(), bv.NewBatch()
		for i := start; i < min(start+batch, docs); i++ {
			id := fmt.Sprintf("%09d", docs-i)
			title, body := field(i/7+11), field(i)
			b.Insert(bluge.NewDocument(id).AddField(bluge.NewTextField("title", title).WithAnalyzer(a)).
				AddField(bluge.NewTextField("body", body).WithAnalyzer(a)))
			check(v.Index(id, map[string]string{"title": title, "body": body}))
		}
		check(w.Batch(b))
		check(bv.Batch(v))
	}
	check(w.Close())
	check(bv.Close())
}
