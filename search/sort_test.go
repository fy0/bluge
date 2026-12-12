// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package search

import (
	"bytes"
	"testing"
)

func TestSortOrderCopyOwnsMissingValuePolicy(t *testing.T) {
	order := SortOrder{SortBy(Field("title")), SortBy(Field("date")).Desc()}
	other := order.Copy()
	other[0].Desc()
	other[1].MissingFirst()

	// Missing values use a sentinel that depends on both sort flags.
	missing := &DocumentMatch{}
	if !bytes.Equal(order[0].Value(missing), highTerm) || !bytes.Equal(order[1].Value(missing), lowTerm) {
		t.Fatal("copy changed the original missing-value policy")
	}
	if !bytes.Equal(other[0].Value(missing), lowTerm) || !bytes.Equal(other[1].Value(missing), highTerm) {
		t.Fatal("copy still reads the original sort flags")
	}
}
