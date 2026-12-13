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

var layouts = map[string][]int{
	"ordered":  {100},
	"permuted": {9, 32, 13, 29, 17},
	"prefix":   {11, 5, 23, 2, 17, 36, 6},
}

func build(path, layout string, n int, shuffle bool) {
	opts := mergeplan.DefaultMergePlanOptions
	opts.CalcBudget = func(int64, int64, *mergeplan.Options) int { return 100 }
	w, err := bluge.OpenWriter(bluge.DefaultConfig(path).WithMergePlanOptions(opts))
	check(err)
	defer func() { check(w.Close()) }()
	if textLayouts[layout] != nil {
		buildText(w, layout, n)
		return
	}
	if mixLayouts[layout] != nil {
		buildMix(w, layout, n, shuffle)
		return
	}
	perm := rand.New(rand.NewPCG(0xea8d2b63, 0xc67ac192)).Perm(n)
	key := func(i int) string {
		switch layout {
		case "ordered":
			return fmt.Sprintf("event/%012d", i)
		case "permuted":
			return fmt.Sprintf("doc/%012d%s", perm[i], strings.Repeat("x", perm[i]%23))
		default:
			return fmt.Sprintf("workspace/notes/archive/common-prefix/%012d", n-i)
		}
	}
	r := rand.New(rand.NewPCG(0x6ed8cdd7, 0xa4e9b521))
	a := &analysis.Analyzer{Tokenizer: tokenizer.NewWhitespaceTokenizer()}
	var start, pct int
	for _, weight := range layouts[layout] {
		pct += weight
		end := n * pct / 100
		b := bluge.NewBatch()
		for i := start; i < end; i++ {
			body := strings.Repeat("word ", 1+r.IntN(40))
			for j, prob := range []int{51, 33, 21} {
				if r.IntN(100) < prob {
					body += strings.Repeat([]string{"note ", "draft ", "new "}[j], 1+r.IntN(4))
				}
			}
			if i%401 == 3 {
				body += "legacy "
			}
			d := bluge.NewDocument(key(i)).AddField(bluge.NewKeywordField("type", "memo")).
				AddField(bluge.NewTextField("body", body).WithAnalyzer(a))
			if r.IntN(13) == 0 {
				d.AddField(bluge.NewKeywordField("tag", "pinned"))
			}
			if r.IntN(5) < 2 {
				d.AddField(bluge.NewKeywordField("title", "note"))
			}
			b.Insert(d)
		}
		check(w.Batch(b))
		start = end
	}
	if layout == "prefix" {
		b := bluge.NewBatch()
		for i := 0; i < n; i += 11 {
			b.Delete(bluge.Identifier(key(i)))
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
	all := bluge.NewTermQuery("memo").SetField("type")
	pinned := bluge.NewTermQuery("pinned").SetField("tag")
	title := bluge.NewTermQuery("note").SetField("title").SetBoost(2)
	term := func(s string) bluge.Query { return bluge.NewTermQuery(s).SetField("body") }
	group := func(k int) bluge.Query {
		return bluge.NewBooleanQuery().AddShould(term("note"), term("draft"), term("new")).SetMinShould(k)
	}
	var out []workload
	add := func(name string, q bluge.Query, from int, order ...string) {
		out = append(out, workload{name, bluge.NewTopNSearch(top, q).SetFrom(from).SortBy(order).WithStandardAggregations()})
	}
	for _, dir := range []string{"_id", "-_id"} {
		suffix := "/asc"
		if dir == "-_id" {
			suffix = "/desc"
		}
		add("tie"+suffix, all, 0, "-_score", dir)
		add("sparse"+suffix, pinned, 0, "-_score", dir)
		add("tier"+suffix, bluge.NewBooleanQuery().AddShould(all, title).SetMinShould(1), 0, "-_score", dir)
		add("page"+suffix, all, 37, "-_score", dir)
	}
	add("tie/score", all, 0, "-_score")
	add("miss", term("absent"), 0, "-_score", "_id")
	add("rare", term("legacy"), 0, "-_score", "_id")
	add("or", group(1), 0, "-_score", "_id")
	add("min2", group(2), 0, "-_score", "-_id")
	add("weighted", bluge.NewBooleanQuery().AddShould(group(2), title).SetMinShould(1), 0, "-_score", "_id")
	add("filter", bluge.NewBooleanQuery().AddMust(term("draft")).AddFilter(pinned), 0, "-_score", "_id")
	return out
}
