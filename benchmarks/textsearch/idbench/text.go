// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package main

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/fy0/bluge"
	"github.com/fy0/bluge/analysis"
	"github.com/fy0/bluge/analysis/lang/cjk"
	"github.com/fy0/bluge/analysis/lang/en"
	"github.com/fy0/bluge/analysis/token"
	"github.com/fy0/bluge/analysis/tokenizer"
	"github.com/fy0/bluge/benchmarks/textsearch/zhnotes"
)

const (
	articlesLayout = "articles"
	lexicalLayout  = "lexical"
)

var textLayouts = map[string][]int{
	"notes":        {10, 10, 10, 10, 10, 10, 10, 10, 10, 10},
	"scale":        {4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4},
	articlesLayout: {7, 16, 3, 29, 5, 31, 9},
}

func buildText(w *bluge.Writer, layout string, n int) {
	next := noteSource()
	if layout == articlesLayout {
		next = articleSource(n)
	}
	start, pct := 0, 0
	for _, weight := range textLayouts[layout] {
		pct += weight
		end := n * pct / 100
		b := bluge.NewBatch()
		for i := start; i < end; i++ {
			b.Insert(next(i))
		}
		check(w.Batch(b))
		start = end
	}
}

// Same source and generator as the cross-engine benchmark, analyzed from
// raw text here. Fixed segment boundaries keep internal numbers comparable.
func noteSource() func(int) *bluge.Document {
	docs, _ := zhnotes.BuildDataset()
	rng := mixRandom(2026, 1212)
	pick := func() zhnotes.Doc { return docs[rng.IntN(len(docs))] }
	a := &analysis.Analyzer{
		Tokenizer:    tokenizer.NewUnicodeTokenizer(),
		TokenFilters: []analysis.TokenFilter{cjk.NewWidthFilter(), token.NewLowerCaseFilter(), cjk.NewBigramFilter(true)},
	}
	return func(i int) *bluge.Document {
		var doc zhnotes.Doc
		if i < len(docs) {
			doc = docs[i]
		} else {
			doc = pick()
			doc.Content += "\n" + pick().Content
			if i%20 == 0 {
				for range 8 {
					doc.Content += "\n" + pick().Content
				}
			}
			doc.ID = "note:" + strconv.Itoa(i)
			doc.Content += "\n编号 " + strconv.Itoa(i)
		}
		return bluge.NewDocument("memo:" + doc.ID).
			AddField(bluge.NewTextField("title", doc.Title).WithAnalyzer(a)).
			AddField(bluge.NewTextField("body", doc.Content).WithAnalyzer(a))
	}
}

// Independent English fixture. Correlate words within sentences, vary
// length and topic by document, and store positions only on the title.
func articleSource(n int) func(int) *bluge.Document {
	rng := mixRandom(90283, 24109)
	ids := mixRandom(7311, 9978).Perm(n)
	a := en.NewAnalyzer()
	sentences := []string{
		"The service is running on a shared network.",
		"Engineers are building indexes for the archive.",
		"The project tracks release dates and build times.",
		"Writers publish articles in the search library.",
		"The network service sends a report after every backup.",
		"A fast search index can save time.",
		"Regional teams are restoring the archive.",
		"The monthly reports include service costs and storage.",
		"Library staff reviewed search results from the collection.",
		"The compiler builds a package for each platform.",
		"Field notes describe birds in the mountains.",
		"A visitor recorded rainfall near the lake.",
	}
	return func(i int) *bluge.Document {
		topic := rng.IntN(len(sentences))
		title := sentences[topic]
		var body strings.Builder
		length := 1 + rng.IntN(7)
		if rng.IntN(11) == 0 {
			length += 12 + rng.IntN(33)
		}
		for range length {
			j := topic
			if rng.IntN(4) != 0 {
				j = rng.IntN(len(sentences))
			}
			body.WriteString(sentences[j])
			body.WriteByte(' ')
		}
		if i%941 == 13 {
			body.WriteString("Uncommon migration checklist.")
		}
		return bluge.NewDocument(fmt.Sprintf("post-%08d", ids[i])).
			AddField(bluge.NewTextField("title", title).WithAnalyzer(a).SearchTermPositions().StoreValue()).
			AddField(bluge.NewTextField("body", body.String()).WithAnalyzer(a)).
			AddField(bluge.NewKeywordField("release", fmt.Sprintf("v2.%d.%d", i%31, i%7)))
	}
}

func textCases(layout string) []workload {
	var out []workload
	add := func(name string, q bluge.Query) {
		for j, order := range [][]string{{"-_score"}, {"-_score", "_id"}} {
			req := bluge.NewTopNSearch(top, q).SortBy(order).WithStandardAggregations()
			out = append(out, workload{name + []string{"/score", "/asc"}[j], req})
		}
	}
	if layout == "notes" || layout == "scale" {
		a := cjk.Analyzer()
		_, qs := zhnotes.BuildDataset()
		for _, q := range qs {
			field := func(name string, boost float64) bluge.Query {
				var words []bluge.Query
				for _, word := range strings.Fields(q.Text) {
					n := len(a.Analyze([]byte(word)))
					if n > 0 {
						words = append(words, bluge.NewMatchQuery(word).SetAnalyzer(a).SetField(name).SetBoost(boost).SetMinShould((n+1)/2))
					}
				}
				if len(words) == 0 {
					return bluge.NewMatchNoneQuery()
				}
				if len(words) == 1 {
					return words[0]
				}
				return bluge.NewBooleanQuery().AddMust(words...)
			}
			add(q.ID, bluge.NewBooleanQuery().AddShould(field("title", 2), field("body", 1)).SetMinShould(1))
		}
		return out
	}
	a := en.NewAnalyzer()
	body := func(text string) *bluge.MatchQuery { return bluge.NewMatchQuery(text).SetField("body").SetAnalyzer(a) }
	add("single", body("services"))
	add("rare", body("checklists"))
	add("stem", body("run"))
	add("wide", body("running published archives backup rainfall builds searches"))
	add("quorum", body("build services reports library search network").SetMinShould(4))
	add("and", body("service building indexes").SetOperator(bluge.MatchQueryOperatorAnd))
	add("weighted", bluge.NewBooleanQuery().AddShould(
		bluge.NewMatchQuery("search").SetAnalyzer(a).SetField("title").SetBoost(3),
		body("archive indexing service").SetMinShould(2)).SetMinShould(1))
	if layout != lexicalLayout {
		add("phrase", bluge.NewMatchPhraseQuery("fast search").SetField("title").SetAnalyzer(a))
	}
	add("keyword", bluge.NewTermQuery("v2.3.1").SetField("release"))
	return out
}
