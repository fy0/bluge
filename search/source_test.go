// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package search

import (
	"reflect"
	"testing"

	"github.com/fy0/bluge/numeric"
)

func TestFieldSourceFirstTerm(t *testing.T) {
	zero := numeric.MustNewPrefixCodedInt64(17, 0)
	shifted := numeric.MustNewPrefixCodedInt64(17, 8)
	for _, values := range [][][]byte{
		nil, {nil}, {{}}, {[]byte("note")}, {zero}, {shifted, zero},
		{zero, zero}, {zero, shifted}, {zero, []byte("xyz")}, {{0xff}, zero},
	} {
		d := &DocumentMatch{}
		for _, value := range values {
			d.addDocValue("key", value)
		}
		want := firstTerm(RemoveNumericPaddedTerms(values))
		if got := Field("key").Value(d); !reflect.DeepEqual(got, want) {
			t.Errorf("keys %x got %x want %x", values, got, want)
		}
	}
}
