// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package index

import (
	"context"
	"math"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/fy0/bluge/internal/scoreblock"
	"github.com/fy0/bluge/internal/zapxbluge"
)

type postingKey struct{ field, term string }

type postingColumns struct {
	mu     sync.Mutex
	bytes  atomic.Uint64
	views  map[postingKey]scoreblock.View
	closed bool
}

func (c *postingColumns) close() {
	c.mu.Lock()
	c.closed = true
	c.views = nil
	c.bytes.Store(0)
	c.mu.Unlock()
}

// PostingCacheBytes reports the budget charged for decoded columns,
// including reservations for in-progress decodes.
func (i *Snapshot) PostingCacheBytes() uint64 { return i.columns.bytes.Load() }

// ScoringColumn is used only after a query switches to dense scoring.
// Reject borrowed partitions and query-specific intersections. The key,
// document numbers and live set are all scoped to this immutable snapshot.
func (r postingBatchReader) ScoringColumn(ctx context.Context, owner any, term string) (scoreblock.View, error) {
	s := r.snapshot
	if s == nil || owner != s || !r.recycle || r.intersected || len(s.segment) == 0 {
		return scoreblock.View{}, nil
	}
	if s.parent.config.PostingCacheBytes == 0 || string(r.term) != term {
		return scoreblock.View{}, nil
	}
	last := len(s.segment) - 1
	docs := s.offsets[last] + s.segment[last].segment.Count()
	// At one posting per eight documents the column costs about as
	// much as materializing the list of raw scoring triples.
	if docs < 1024 || docs > math.MaxInt/4 || r.Count()*8 < docs {
		return scoreblock.View{}, nil
	}
	for _, part := range s.segment {
		if part.segment.Type() != zapxbluge.Type || part.segment.Version() != zapxbluge.Version {
			return scoreblock.View{}, nil
		}
	}
	// The term searcher holds a stable string even if a caller reused
	// the byte buffer originally passed to PostingsIterator.
	return s.scoringColumn(ctx, docs, postingKey{field: r.field, term: term})
}

func (s *Snapshot) scoringColumn(ctx context.Context, docs uint64, key postingKey) (scoreblock.View, error) {
	c := &s.columns
	budget := s.parent.config.PostingCacheBytes
	c.mu.Lock()
	if v, ok := c.views[key]; ok {
		c.mu.Unlock()
		return v, nil
	}
	// Reserve the array and allow space for a map entry and owned key.
	// An empty view prevents duplicate work. A concurrent reader uses
	// its existing stream instead of waiting for a cold decode.
	header := uint64(128 + len(key.field) + len(key.term))
	size := scoreblock.Bytes(docs)
	if c.closed || size+header > budget-c.bytes.Load() {
		c.mu.Unlock()
		return scoreblock.View{}, nil
	}
	if c.views == nil {
		c.views = make(map[postingKey]scoreblock.View)
	}
	key.field = strings.Clone(key.field)
	key.term = strings.Clone(key.term)
	c.views[key] = scoreblock.View{}
	c.bytes.Add(size + header)
	c.mu.Unlock()

	v, err := s.loadColumn(ctx, docs, key)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return scoreblock.View{}, err
	}
	if err != nil {
		delete(c.views, key)
		c.bytes.Store(c.bytes.Load() - header - size)
		return scoreblock.View{}, err
	}
	if !v.Valid() {
		// Remember an unsupported encoding without retaining the array.
		c.bytes.Store(c.bytes.Load() - size)
	}
	c.views[key] = v
	return v, nil
}

func (i *Snapshot) loadColumn(ctx context.Context, docs uint64, key postingKey) (scoreblock.View, error) {
	it, err := i.PostingsIterator([]byte(key.term), key.field, true, true, false)
	if err != nil {
		return scoreblock.View{}, err
	}
	defer it.Close()
	p, ok := it.(*postingsIterator)
	if !ok {
		return scoreblock.View{}, nil
	}
	r := p.PostingBatchReader()
	if r == nil {
		return scoreblock.View{}, nil
	}
	return scoreblock.Load(ctx, docs, r)
}
