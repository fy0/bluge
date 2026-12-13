// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package zapxbluge

import "github.com/fy0/bluge/internal/scoreblock"

func (p *postingsIteratorAdapter) AppendScoringSegment(s *scoreblock.Stream, from, to uint64) bool {
	return p.inner.AppendScoringSegment(s, from, to)
}
