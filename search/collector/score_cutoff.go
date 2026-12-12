// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package collector

import (
	"bytes"

	"github.com/fy0/bluge/numeric"
	"github.com/fy0/bluge/search"
)

// scoreCutoff excludes candidates before loading secondary sort fields.
// Per-hit aggregations always get the complete document instead.
type scoreCutoff struct {
	enabled, reverse bool
	cursor           *search.DocumentMatch
	cursorScore      int64
	byID, idDesc     bool
	ids              search.IDComparator
}

func (hc *TopNCollector) scoreCutoff(perHit *search.Bucket) scoreCutoff {
	if perHit != nil || len(hc.sort) < 2 {
		return scoreCutoff{}
	}
	order := hc.sort
	if hc.reverse {
		order = order.Copy()
		order.Reverse()
	}
	if !order[:1].IsScoreDescending() {
		return scoreCutoff{}
	}
	c := scoreCutoff{enabled: true, reverse: hc.reverse, byID: order.IsScoreThenID()}
	if c.byID {
		c.idDesc = order.IDDescending() != hc.reverse
	}
	// Invalid or noncanonical cursor bytes still use the full byte comparison.
	if after := hc.searchAfter; after != nil && len(after.SortValue) == len(order) {
		key := after.SortValue[0]
		if n, err := numeric.PrefixCoded(key).Int64(); err == nil && bytes.Equal(key, numeric.MustNewPrefixCodedInt64(n, 0)) {
			c.cursor, c.cursorScore = after, n
		}
	}
	return c
}

func (c *scoreCutoff) reject(d, worst *search.DocumentMatch) (bool, error) {
	if !c.enabled {
		return false, nil
	}
	// Use the same total ordering as ScoreSource, including -0 and NaNs.
	score := numeric.Float64ToInt64(d.Score)
	if c.cursor != nil {
		if score != c.cursorScore {
			if (score > c.cursorScore) != c.reverse {
				return true, nil
			}
		} else if c.byID {
			if before, err := c.losesTie(d, c.cursor, true); before || err != nil {
				return before, err
			}
		}
	}
	if worst != nil {
		threshold := numeric.Float64ToInt64(worst.Score)
		if score != threshold {
			return (score < threshold) != c.reverse, nil
		}
		if c.byID {
			return c.losesTie(d, worst, false)
		}
	}
	return false, nil
}

func (c *scoreCutoff) losesTie(d, bound *search.DocumentMatch, cursor bool) (bool, error) {
	if len(d.DocValues("_id")) != 0 {
		return false, nil
	}
	cmp, known, err := c.ids.CompareMatch(d, bound.SortValue[1])
	if !known || err != nil {
		return false, err
	}
	if c.idDesc {
		cmp = -cmp
	}
	// Equal IDs are excluded at the cursor and lose against earlier hits.
	if cursor {
		return cmp <= 0, nil
	}
	return cmp >= 0, nil
}
