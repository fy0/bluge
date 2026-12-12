// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package main

import (
	"fmt"
	"math/rand/v2"
	"strings"

	"github.com/fy0/bluge"
	"github.com/fy0/bluge/analysis"
	"github.com/fy0/bluge/analysis/tokenizer"
)

var mixLayouts = map[string][]int{
	"short": {31, 17, 24, 28},
	"long":  {12, 7, 19, 41, 13, 8},
	"churn": {12, 7, 19, 41, 13, 8},
}

func mixRandom(a, b uint64) *rand.Rand {
	return rand.New(rand.NewPCG(a, b)) // #nosec G404 -- repeatable synthetic benchmark inputs
}

// Vary local density independently of segment boundaries. All three indexes
// use the same term occurrences and IDs before the final deletion batch.
func buildMix(w *bluge.Writer, layout string, n int, shuffle bool) {
	bodySeed, idSeed := uint64(0x35b07627), uint64(0x68121a3c)
	if shuffle {
		bodySeed, idSeed = 0x65a30931, 0x9bfc830d
	}
	r := mixRandom(bodySeed, 0x2161a798)
	keys := mixRandom(idSeed, 0xb8d8023a).Perm(n)
	id := func(i int) string { return fmt.Sprintf("entry-%012x", keys[i]) }
	a := &analysis.Analyzer{Tokenizer: tokenizer.NewWhitespaceTokenizer()}
	var start, pct int
	for _, weight := range mixLayouts[layout] {
		pct += weight
		end := n * pct / 100
		b := bluge.NewBatch()
		for i := start; i < end; i++ {
			padding := 2 + r.IntN(23)
			if layout != "short" {
				padding += 128 + (i*43)%211
			}
			var body strings.Builder
			body.WriteString(strings.Repeat("pad ", padding))
			for j, prob := range []int{88, 74, 61, 52, 41, 32, 23, 14, 5, 2} {
				if (i/733+j)%3 == 1 {
					prob /= 3
				}
				if r.IntN(100) < prob {
					tf := 1 + r.IntN(8)
					if r.IntN(97) == 0 {
						tf += 64
					}
					body.WriteString(strings.Repeat(fmt.Sprintf("t%d ", j), tf))
				}
			}
			if i%577 == 29 {
				body.WriteString("needle")
			}
			d := bluge.NewDocument(id(i)).AddField(bluge.NewKeywordField("type", "entry")).
				AddField(bluge.NewTextField("body", body.String()).WithAnalyzer(a))
			if r.IntN(100) < 27 {
				d.AddField(bluge.NewKeywordField("title", "t4"))
			}
			b.Insert(d)
		}
		check(w.Batch(b))
		start = end
	}
	if layout == "churn" {
		b := bluge.NewBatch()
		var order []int
		if shuffle {
			order = mixRandom(31, 931).Perm(n)
		}
		for i := 5; i < n; i += 17 {
			target := i
			if shuffle {
				target = order[i]
			}
			b.Delete(bluge.Identifier(id(target)))
		}
		check(w.Batch(b))
	}
}

func mixCases() []workload {
	body := func(t string) bluge.Query { return bluge.NewTermQuery(t).SetField("body") }
	var wide []bluge.Query
	for i := range 8 {
		wide = append(wide, body(fmt.Sprintf("t%d", i)))
	}
	group := func(k int, clauses ...bluge.Query) *bluge.BooleanQuery {
		return bluge.NewBooleanQuery().AddShould(clauses...).SetMinShould(k)
	}
	title := bluge.NewTermQuery("t4").SetField("title").SetBoost(2.6)
	var out []workload
	for _, c := range []struct {
		name string
		q    bluge.Query
	}{
		{"wide", group(1, wide...)},
		{"six", group(6, wide...)},
		{"two", group(2, wide[2:6]...)},
		{"and", bluge.NewBooleanQuery().AddMust(wide[:3]...)},
		{"weighted", group(1, title, group(3, wide[1:6]...).SetBoost(0.85))},
		{"mixed", group(1, wide[0], body("needle"))},
		{"sparse", group(1, body("t8"), body("t9"), body("needle"))},
		{"common", wide[0]},
		{"tail", body("needle")},
	} {
		for j, order := range [][]string{{"-_score"}, {"-_score", "_id"}} {
			name := c.name + []string{"/score", "/asc"}[j]
			req := bluge.NewTopNSearch(top, c.q).SortBy(order).WithStandardAggregations()
			out = append(out, workload{name, req})
		}
	}
	return out
}
