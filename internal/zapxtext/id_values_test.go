// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package zap

import (
	"bytes"
	"sync"
	"testing"

	index "github.com/blevesearch/bleve_index_api"
)

func idTestSegment(t *testing.T, value []byte) *SegmentBase {
	t.Helper()
	var out bytes.Buffer
	coder := newChunkedContentCoder(docValueChunkSize+2, &out)
	for _, num := range []uint64{0, 7, docValueChunkSize - 1, docValueChunkSize + 1} {
		if err := coder.Add(num, append(bytes.Clone(value), index.DocValueTermSeparator)); err != nil {
			t.Fatal(err)
		}
	}
	if err := coder.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := coder.Write(); err != nil {
		t.Fatal(err)
	}
	sb := &SegmentBase{mem: out.Bytes(), numDocs: docValueChunkSize + 3, fieldsMap: map[string]uint16{"_id": 1}, fieldsInv: []string{"_id"}}
	reader, err := sb.loadFieldDocValueReader("_id", 0, uint64(out.Len()))
	if err != nil {
		t.Fatal(err)
	}
	sb.fieldDvReaders = [][]*docValueReader{{reader}}
	sb.idValues = newIDValueCache(sb.numDocs, len(reader.chunkOffsets))
	return sb
}

func TestIDValueCacheShared(t *testing.T) {
	sb := idTestSegment(t, []byte("example"))
	initial := sb.Size()
	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, num := range []uint64{7, 0, 1, 1023, 1024, 1025, 1026, 7} {
				want := num == 0 || num == 7 || num == 1023 || num == 1025
				seen := false
				_, err := sb.VisitDocValues(num, []string{"_id"}, func(_ string, v []byte) {
					if string(v) != "example" || seen {
						t.Errorf("doc %d got %q", num, v)
					}
					v[0] = 'X'
					seen = true
				}, nil)
				if err != nil || seen != want {
					t.Errorf("doc %d seen %v err %v", num, seen, err)
				}
			}
		}()
	}
	wg.Wait()
	state, err := sb.VisitDocValues(7, []string{"_id"}, discardDocValue, nil)
	if err != nil || state.BytesRead() != 0 || sb.Size() <= initial {
		t.Fatalf("cache miss or missing size, err %v", err)
	}
	other := idTestSegment(t, []byte("another"))
	var got string
	_, err = other.VisitDocValues(7, []string{"_id"}, func(_ string, v []byte) { got = string(v) }, state)
	if err != nil || got != "another" {
		t.Fatalf("cross-segment read %q: %v", got, err)
	}
}

func TestIDValueCacheFallback(t *testing.T) {
	for _, oversized := range []bool{false, true} {
		v := []byte("not cached")
		if oversized {
			v = bytes.Repeat([]byte("x"), 70000)
		}
		sb := idTestSegment(t, v)
		if !oversized {
			sb.idValues.bytes.Store(maxIDCacheBytes - 1)
		}
		for range 2 {
			var got []byte
			_, err := sb.VisitDocValues(7, []string{"_id"}, func(_ string, value []byte) { got = value }, nil)
			if err != nil || !bytes.Equal(v, got) || sb.idValues.blocks[0].offsets != nil {
				t.Fatalf("invalid fallback, got %d bytes: %v", len(got), err)
			}
		}
	}
}

func TestIDValueCacheCorrupt(t *testing.T) {
	sb := idTestSegment(t, []byte("abc"))
	// The first offset delta must not exceed the decoded payload.
	sb.mem[2] = 125
	for range 2 {
		if _, err := sb.VisitDocValues(0, []string{"_id"}, discardDocValue, nil); err == nil {
			t.Fatal("accepted invalid ID offsets")
		}
	}
}
