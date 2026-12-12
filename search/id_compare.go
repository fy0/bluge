// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package search

import (
	"bytes"

	"github.com/fy0/bluge/internal/idblock"
)

type idBlockProvider interface {
	IDSortBlock(owner any, number uint64) (idblock.View, uint64, uint64, error)
}

// IDComparator caches one immutable chunk per collector. An invalid view within
// a valid range means the normal DocValues path is required for that chunk.
type IDComparator struct {
	reader     MatchReader
	block      idblock.View
	first, end uint64
}

func (c *IDComparator) load(r MatchReader, n uint64) error {
	if n >= c.first && n < c.end && c.reader == r {
		return nil
	}
	*c = IDComparator{}
	if provider, ok := r.(idBlockProvider); ok {
		b, first, end, err := provider.IDSortBlock(r, n)
		if err != nil {
			return err
		}
		if first <= n && n < end {
			c.reader, c.block, c.first, c.end = r, b, first, end
		}
	}
	return nil
}

// CompareMatch compares the single ID of m with key in ascending byte
// order. When known is false the caller must compute the ordinary sort key.
func (c *IDComparator) CompareMatch(m *DocumentMatch, key []byte) (cmp int, known bool, err error) {
	return c.Compare(m.reader, m.Number, key)
}

// Compare returns the same comparison for a raw document number.
func (c *IDComparator) Compare(r MatchReader, n uint64, key []byte) (cmp int, known bool, err error) {
	if err := c.load(r, n); err != nil || !c.block.Valid() {
		return 0, false, err
	}
	return c.CompareCached(n, key), true, nil
}

// CompareCached is for rows already verified to be in the current view.
func (c *IDComparator) CompareCached(n uint64, key []byte) int {
	return c.block.Compare(uint16(n-c.first), key)
}

// CanBeat conservatively includes any numbers outside the current chunk.
// The document range is inclusive. Equality never proves a loss.
func (c *IDComparator) CanBeat(r MatchReader, first, last uint64, key []byte, desc bool) (bool, error) {
	if last < first || last-first >= 1024 {
		return true, nil
	}
	if err := c.load(r, first); err != nil || !c.block.Valid() || last >= c.end {
		return true, err
	}
	return c.block.CanBeat(uint16(first-c.first), uint16(last-c.first), key, desc), nil
}

// Improving reports whether all IDs in the current view strictly improve
// in the requested direction as document numbers increase.
func (c *IDComparator) Improving(desc bool) bool {
	return c.block.Valid() && c.block.Improving(desc)
}

// Contains checks the snapshot and global range without changing the view.
func (c *IDComparator) Contains(r MatchReader, number uint64) bool {
	return number >= c.first && number < c.end && c.reader == r
}

// ReplaceTie replaces an internal heap entry with an equal-score candidate
// immediately after a successful Compare. Reuse the encoded score and ID
// buffer. The heap is private until FinishTies separates the two values.
func (c *IDComparator) ReplaceTie(m *DocumentMatch, n uint64) {
	m.Number, m.HitNumber = n, int(n)+1
	m.reader = c.reader
	m.SortValue[1] = c.block.Copy(uint16(n-c.first), m.SortValue[1])
	m.idValues = m.SortValue[1:2:2]
}

// FinishTies gives callers independently owned DocValues and sort keys.
func (c *IDComparator) FinishTies(matches DocumentMatchCollection) {
	for _, m := range matches {
		if len(m.idValues) == 1 && len(m.SortValue) > 1 && &m.idValues[0] == &m.SortValue[1] {
			m.idValues = [][]byte{bytes.Clone(m.SortValue[1])}
		}
	}
}
