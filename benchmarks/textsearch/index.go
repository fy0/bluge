package main

import (
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"

	"github.com/blevesearch/bleve/v2"
	_ "github.com/blevesearch/bleve/v2/analysis/analyzer/custom"
	_ "github.com/blevesearch/bleve/v2/analysis/tokenizer/whitespace"
	"github.com/fy0/bluge"
	"github.com/fy0/bluge/analysis"
	"github.com/fy0/bluge/analysis/lang/cjk"
	"github.com/fy0/bluge/analysis/token"
	"github.com/fy0/bluge/analysis/tokenizer"
	"github.com/fy0/bluge/benchmarks/textsearch/zhnotes"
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

// Keep the first 207 notes intact. Extra documents are for timing only.
func noteSource() func(int) (string, string, string) {
	base, _ := zhnotes.BuildDataset()
	rng := rand.New(rand.NewPCG(2026, 1212))
	a := &analysis.Analyzer{
		Tokenizer: tokenizer.NewUnicodeTokenizer(),
		TokenFilters: []analysis.TokenFilter{
			cjk.NewWidthFilter(), token.NewLowerCaseFilter(), cjk.NewBigramFilter(true),
		},
	}
	tokens := func(s string) string {
		var terms []string
		for _, t := range a.Analyze([]byte(s)) {
			terms = append(terms, string(t.Term))
		}
		return strings.Join(terms, " ")
	}
	pick := func() zhnotes.Doc { return base[rng.IntN(len(base))] }
	return func(i int) (string, string, string) {
		if i < len(base) {
			d := base[i]
			return "memo:" + d.ID, tokens(d.Title), tokens(d.Content)
		}
		d := pick()
		body := d.Content + "\n" + pick().Content
		if i%20 == 0 {
			for range 8 {
				body += "\n" + pick().Content
			}
		}
		id := strconv.Itoa(i)
		return "memo:note:" + id, tokens(d.Title), tokens(body + "\n编号 " + id)
	}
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
	source := func(i int) (string, string, string) {
		return fmt.Sprintf("%09d", docs-i), field(i/7 + 11), field(i)
	}
	if *notes {
		source = noteSource()
	}
	for start := 0; start < docs; start += batch {
		b, v := bluge.NewBatch(), bv.NewBatch()
		for i := start; i < min(start+batch, docs); i++ {
			id, title, body := source(i)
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
