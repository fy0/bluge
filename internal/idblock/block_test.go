// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package idblock

import (
	"bytes"
	"fmt"
	"testing"
)

func TestBoundsNeverLoseAWinner(t *testing.T) {
	for _, direction := range []int{1, -1, 0} {
		var data []byte
		offsets := []uint16{0}
		for i := range 177 {
			n := 200 + i*direction
			if direction == 0 {
				n = (i * 67) % 89 // Repeated, shuffled keys with a short final group.
			}
			data = fmt.Appendf(data, "文-%03d\xff", n)
			offsets = append(offsets, uint16(len(data)))
		}
		var b Block
		if !b.Init(data, offsets, 0xff) {
			t.Fatal("valid block rejected")
		}
		v := b.View()
		if v.Improving(true) != (direction == 1) || v.Improving(false) != (direction == -1) {
			t.Fatal("incorrect monotonicity")
		}
		for first := uint16(0); first < 177; first += 9 {
			for last := first; last < 177; last += 11 {
				for _, key := range [][]byte{[]byte("文-063"), []byte("文-200"), v.Copy(last, nil), v.Copy(first, nil)} {
					for _, desc := range []bool{true, false} {
						if v.CanBeat(first, last, key, desc) {
							continue
						}
						for n := first; n <= last; n++ {
							cmp := bytes.Compare(data[offsets[n]:offsets[n+1]-1], key)
							if cmp == 0 || (cmp > 0) == desc {
								t.Fatalf("skipped row %d range %d-%d key %q desc %t", n, first, last, key, desc)
							}
						}
					}
				}
			}
		}
	}
}

func TestIDBlockAmbiguousRows(t *testing.T) {
	for _, data := range []string{"", "\xff", "a\xffb\xff", "unterminated"} {
		var b Block
		if b.Init([]byte(data), []uint16{0, uint16(len(data))}, 0xff) {
			t.Fatalf("accepted ambiguous row %q", data)
		}
	}
	var b Block
	if !b.Init([]byte("a\xffa\xffb\xff"), []uint16{0, 2, 4, 6}, 0xff) || b.View().Improving(true) {
		t.Fatal("equal adjacent keys cannot be strictly improving")
	}
}
