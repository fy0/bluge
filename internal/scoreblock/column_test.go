// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package scoreblock

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/fy0/bluge/segment"
)

type columnReader func([]segment.RawPosting) (int, error)

func (r columnReader) NextBatch(dst []segment.RawPosting) (int, error) { return r(dst) }

func TestColumnBoundaries(t *testing.T) {
	rows := []segment.RawPosting{
		{Number: 0, Frequency: 1},
		{Number: 63, Frequency: 255, Norm: 65535},
		{Number: 64, Frequency: 3, Norm: 4},
		{Number: 128, Frequency: 5, Norm: 6},
	}
	remaining := rows
	v, err := Load(context.Background(), 129, columnReader(func(dst []segment.RawPosting) (int, error) {
		n := copy(dst[:2], remaining)
		remaining = remaining[n:]
		return n, nil
	}))
	if err != nil || !v.Valid() {
		t.Fatalf("load: valid=%t err=%v", v.Valid(), err)
	}
	for i, want := range []uint64{1 | 1<<63, 1, 1, 0} {
		base := uint64(i * 64)
		next := base + 64
		if base >= 129 {
			next = math.MaxUint64
		}
		if mask, end := v.Mask(base); mask != want || end != next {
			t.Fatalf("mask at %d: got %#x, %d, want %#x, %d", base, mask, end, want, next)
		}
	}
	for _, row := range rows {
		if f, n := v.Value(row.Number); f != row.Frequency || n != row.Norm {
			t.Fatalf("value for %+v: got %d, %d", row, f, n)
		}
	}
	if Bytes(129) != 3*Bytes(64) || Bytes(128) != 2*Bytes(64) || Bytes(0) != 0 {
		t.Fatal("incorrect block rounding")
	}
}

func TestColumnRejectsPartialLoads(t *testing.T) {
	for _, bad := range []segment.RawPosting{
		{Number: 1}, {Number: 1, Frequency: -1}, {Number: 1, Frequency: 256},
		{Number: 1, Frequency: 1, Norm: 65536}, {Number: 2, Frequency: 1},
	} {
		rows := []segment.RawPosting{{Frequency: 1}, bad}
		v, err := Load(context.Background(), 2, columnReader(func(dst []segment.RawPosting) (int, error) {
			n := copy(dst, rows)
			rows = rows[n:]
			return n, nil
		}))
		if err != nil || v.Valid() {
			t.Fatalf("invalid row %+v: valid=%t err=%v", bad, v.Valid(), err)
		}
	}
	for _, want := range []error{context.Canceled, errors.New("read failed")} {
		ctx, cancel := context.WithCancel(context.Background())
		reads := 0
		v, err := Load(ctx, 2, columnReader(func(dst []segment.RawPosting) (int, error) {
			reads++
			if reads > 1 {
				return 0, want
			}
			dst[0] = segment.RawPosting{Frequency: 1}
			if want == context.Canceled {
				cancel()
			}
			return 1, nil
		}))
		cancel()
		if !errors.Is(err, want) || v.Valid() || (want == context.Canceled && reads != 1) {
			t.Fatalf("wanted %v: valid=%t err=%v reads=%d", want, v.Valid(), err, reads)
		}
	}
}
