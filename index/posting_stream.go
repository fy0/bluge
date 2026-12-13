// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package index

import "github.com/fy0/bluge/internal/scoreblock"

// ScoringStream is a terminal alternative to NextBatch. Build masks only
// for frequent terms on a full snapshot. Bound scratch to 128 segment spans
// and two 128 KiB masks per term. Preparation never moves a decoder, so an
// unsupported segment can still decline the whole stream.
func (r postingBatchReader) ScoringStream(stream *scoreblock.Stream) {
	s := r.snapshot
	if s == nil || !r.recycle || r.intersected || len(s.segment) == 0 || len(s.segment) > 128 || len(r.iterators) != len(s.segment) {
		return
	}
	last := len(s.segment) - 1
	docs := s.offsets[last] + s.segment[last].segment.Count()
	if docs < 1024 || docs > 1<<20 || r.Count()*8 < docs {
		return
	}
	stream.Init(docs)
	for j, it := range r.iterators {
		src, ok := it.(interface {
			AppendScoringSegment(*scoreblock.Stream, uint64, uint64) bool
		})
		if !ok || !src.AppendScoringSegment(stream, s.offsets[j], s.offsets[j]+s.segment[j].segment.Count()) {
			stream.Release()
			return
		}
	}
}
