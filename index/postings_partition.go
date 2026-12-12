// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package index

import (
	"fmt"

	"github.com/fy0/bluge/internal/zapxbluge"
	"github.com/fy0/bluge/segment"
)

// PartitionCount is nonzero only for untouched scoring iterators. Each
// partition borrows entire segment decoders until the owner is closed.
func (i *postingsIterator) PartitionCount(owner any) int {
	if !i.recycle || i.snapshot == nil || owner != i.snapshot || i.nextID != 0 || i.segmentOffset != 0 ||
		!i.includeFreq || !i.includeNorm || i.includeTermVectors {
		return 0
	}
	if len(i.snapshot.parent.config.virtualFields[documentIDField]) != 0 {
		return 0
	}
	for _, s := range i.snapshot.segment {
		if s.segment.Type() != zapxbluge.Type || s.segment.Version() != zapxbluge.Version {
			return 0
		}
	}
	return len(i.iterators)
}

func (i *postingsIterator) PartitionWeight(j int) uint64 {
	return i.iterators[j].Count()
}

// Partition borrows [first,end) without renumbering documents. Never recycle
// the view or issue a rewind on it: the parent owns all its decoders.
func (i *postingsIterator) Partition(first, end int) segment.PostingsIterator {
	return &partitionIterator{
		postingsIterator: postingsIterator{
			snapshot:      i.snapshot,
			postings:      i.postings[first:end:end],
			iterators:     i.iterators[:end:end],
			segmentOffset: first,
			includeFreq:   true,
			includeNorm:   true,
			// A short list in a partition is an unskippable block even if no
			// segment in this particular range has its own impact table.
			impactState: 1,
		},
		start: i.snapshot.offsets[first],
		limit: i.snapshot.offsets[end-1] + i.snapshot.segment[end-1].segment.Count(),
	}
}

type partitionIterator struct {
	postingsIterator
	start, limit uint64
}

func (i *partitionIterator) Advance(n uint64) (segment.Posting, error) {
	n = max(n, i.start)
	if n >= i.limit {
		return nil, nil
	}
	if n < i.nextID {
		return nil, fmt.Errorf("cannot rewind borrowed posting partition to %d", n)
	}
	return i.postingsIterator.Advance(n)
}

func (i *partitionIterator) AdvanceShallow(n uint64) (uint64, []segment.Impact, bool, error) {
	if n >= i.limit {
		return 0, nil, false, nil
	}
	return i.postingsIterator.AdvanceShallow(max(n, i.start))
}

func (*partitionIterator) Close() error { return nil }
