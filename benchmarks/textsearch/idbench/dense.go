// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package main

import "github.com/fy0/bluge"

// These queries reuse the snapshots, but change the expression trees,
// boosts and offsets independently of the score-tie workload.
func denseCases() []workload {
	term := func(field, token string, boost float64) bluge.Query {
		return bluge.NewTermQuery(token).SetField(field).SetBoost(boost)
	}
	group := func(k int, boost float64, clauses ...bluge.Query) bluge.Query {
		return bluge.NewBooleanQuery().AddShould(clauses...).SetMinShould(k).SetBoost(boost)
	}
	word := term("body", "word", 0.6)
	draft := term("body", "draft", 1.15)
	recent := term("body", "new", 1.7)
	note := term("body", "note", 1)
	title := term("title", "note", 2.35)
	pin := term("tag", "pinned", 1.38)
	var out []workload
	for _, c := range []struct {
		name string
		from int
		q    bluge.Query
	}{
		{"union", 0, group(1, 1, word, draft, recent)},
		{"pair", 9, group(2, 1.21, draft, note, title)},
		{"quorum", 23, group(3, 1, draft, recent, note, title, pin)},
		{"intersect", 3, bluge.NewBooleanQuery().AddMust(note, draft)},
		{"nested", 61, group(2, 0.93, group(1, 1.31, title, pin), group(2, 0.78, note, recent, draft), word)},
	} {
		for i, keys := range [][]string{{"-_score"}, {"-_score", "_id"}, {"-_score", "-_id"}} {
			name := c.name + []string{"/score", "/asc", "/desc"}[i]
			req := bluge.NewTopNSearch(top, c.q).SetFrom(c.from).SortBy(keys).WithStandardAggregations()
			out = append(out, workload{name, req})
		}
	}
	return out
}
