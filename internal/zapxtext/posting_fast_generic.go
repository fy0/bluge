//go:build !amd64 || purego

// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package zap

import "github.com/fy0/bluge/segment"

func unpackShort([]byte, []uint32, []segment.RawPosting) (int, int) {
	return 0, 0
}
