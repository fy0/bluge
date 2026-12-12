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
	"github.com/fy0/bluge/index/mergeplan"
)

// All layouts receive exactly the same documents. Only batch boundaries and
// an optional final delete batch vary. No query-specific tuning parameters.
type layout struct {
	name    string
	weights []int
	deletes bool
}

var layouts = []layout{
	{"even", []int{1, 1, 1, 1, 1, 1, 1, 1}, false},
	{"skew", []int{2, 8, 1, 44, 3, 4, 7, 31}, false},
	{"deleted", []int{2, 8, 1, 44, 3, 4, 7, 31}, true},
}

func id(i int) string {
	// An odd multiplier gives distinct, non-monotone keys.
	return fmt.Sprintf("%016x", uint64(i+1)*0x9e3779b97f4a7c15)
}

func build(path string, l layout, n int) {
	opts := mergeplan.DefaultMergePlanOptions
	opts.CalcBudget = func(int64, int64, *mergeplan.Options) int { return 100 }
	w, err := bluge.OpenWriter(bluge.DefaultConfig(path).WithMergePlanOptions(opts))
	check(err)
	defer func() { check(w.Close()) }()
	a := &analysis.Analyzer{Tokenizer: tokenizer.NewWhitespaceTokenizer()}
	rng := rand.New(rand.NewPCG(0x549f6c23, 0x98733511))
	tail := rand.NewZipf(rng, 1.13, 1, 4095)
	var total, start, weight int
	for _, x := range l.weights {
		total += x
	}
	for _, x := range l.weights {
		weight += x
		end := n * weight / total
		b := bluge.NewBatch()
		for i := start; i < end; i++ {
			// The head terms are independent. The burst term concentrates in
			// two disjoint ranges. Give some postings multi-byte norms and TF.
			length := 8 + rng.IntN(55)
			if rng.IntN(7) == 0 {
				length += 130 + rng.IntN(160)
			}
			if rng.IntN(200) == 0 {
				length += 1024
			}
			body := strings.Repeat("pad ", length)
			for j, p := range []int{69, 39, 26} {
				if rng.IntN(100) < p {
					freq := 1 + rng.IntN(7)
					if rng.IntN(80) == 0 {
						freq += 64
					}
					body += strings.Repeat([]string{"alpha ", "beta ", "gamma "}[j], freq)
				}
			}
			if i < n/5 || i >= 9*n/10 {
				body += strings.Repeat("burst ", 1+rng.IntN(4))
			}
			body += fmt.Sprintf("tail%d", tail.Uint64())
			d := bluge.NewDocument(id(i)).AddField(bluge.NewTextField("body", body).WithAnalyzer(a))
			if rng.IntN(3) != 0 {
				d.AddField(bluge.NewKeywordField("tag", "equal"))
			}
			if rng.IntN(23) == 0 {
				d.AddField(bluge.NewKeywordField("group", "keep"))
			}
			if rng.IntN(5) == 0 {
				d.AddField(bluge.NewKeywordField("title", "beta"))
			}
			b.Insert(d)
		}
		check(w.Batch(b))
		start = end
	}
	if l.deletes {
		b := bluge.NewBatch()
		for i := 3; i < n; i += 13 {
			b.Delete(bluge.Identifier(id(i)))
		}
		check(w.Batch(b))
	}
}

const top = 10

type workload struct {
	name string
	req  *bluge.TopNSearch
}

func cases() []workload {
	term := func(t string) *bluge.TermQuery { return bluge.NewTermQuery(t).SetField("body") }
	group := func(minimum int) *bluge.BooleanQuery {
		return bluge.NewBooleanQuery().AddShould(term("alpha"), term("beta"), term("gamma")).SetMinShould(minimum)
	}
	var out []workload
	for _, c := range []struct {
		name string
		q    bluge.Query
	}{
		{"miss", term("absent")},
		{"tail", term("tail179")},
		{"random", term("alpha")},
		{"cluster", term("burst")},
		{"ties", bluge.NewTermQuery("equal").SetField("tag")},
		{"or", group(1)},
		{"min2", group(2)},
		{"and", bluge.NewBooleanQuery().AddMust(term("alpha"), term("gamma"))},
		{"filter", bluge.NewBooleanQuery().AddMust(term("beta")).AddFilter(bluge.NewTermQuery("keep").SetField("group"))},
		{"weighted", bluge.NewBooleanQuery().AddShould(group(2), bluge.NewTermQuery("beta").SetField("title").SetBoost(2)).SetMinShould(1)},
	} {
		for _, order := range [][]string{{"-_score"}, {"-_score", "_id"}} {
			name := c.name + "/score"
			if len(order) == 2 {
				name += "+id"
			}
			req := bluge.NewTopNSearch(top, c.q).SortBy(order).WithStandardAggregations()
			out = append(out, workload{name, req})
		}
	}
	return out
}
