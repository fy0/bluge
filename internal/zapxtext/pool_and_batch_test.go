package zap

import (
	"errors"
	"slices"
	"strconv"
	"testing"

	"github.com/RoaringBitmap/roaring/v2"

	"github.com/fy0/bluge/internal/blugeidx"
	blugeseg "github.com/fy0/bluge/segment"
)

func TestVisitStoredFieldsBatch(t *testing.T) {
	docs := make([]blugeseg.Document, 33)
	for pos := range docs {
		doc := newStatsTestDocument(strconv.Itoa(pos), "value")
		doc.fields[1].stored = true
		docs[pos] = doc
	}
	sb := newStatsTestSegment(t, docs...)
	type visit struct {
		num          uint64
		field, value string
	}
	var got []visit
	err := sb.VisitStoredFieldsBatch([]uint64{0, 31, 32}, func(num uint64, field string, _ byte, value []byte, _ []uint64) bool {
		got = append(got, visit{num, field, string(value)})
		return num != 0
	})
	want := []visit{{0, blugeidx.IDFieldName, "0"}, {31, blugeidx.IDFieldName, "31"}, {31, "body", "value"},
		{32, blugeidx.IDFieldName, "32"}, {32, "body", "value"}}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("got %v, %v; want %v", got, err, want)
	}
}

func TestVisitDocumentCtxPoolClearsReferences(t *testing.T) {
	for _, size := range []int{maxVisitDocumentCtxBufCap, maxVisitDocumentCtxBufCap + 1} {
		vdc := &visitDocumentCtx{buf: make([]byte, 1, size), segment: &SegmentBase{}, blockNum: 8}
		vdc.reader.Reset(vdc.buf)
		putVisitDocumentCtx(vdc)
		if vdc.segment != nil || vdc.blockNum != 0 || vdc.reader.Size() != 0 {
			t.Fatal("context retained its previous document")
		}
		if size <= maxVisitDocumentCtxBufCap && len(vdc.buf) != 0 {
			t.Fatal("pooled context did not truncate its buffer")
		}
		if size > maxVisitDocumentCtxBufCap {
			if len(vdc.buf) == 0 {
				t.Fatal("oversized context took the pool return path")
			}
			got := getVisitDocumentCtx()
			if got == vdc {
				t.Fatal("oversized context was returned to the pool")
			}
			putVisitDocumentCtx(got)
		}
	}
}

func TestInterimPoolDiscardsOversizedBuffers(t *testing.T) {
	tests := map[string]func(*interim, *invertedIndexOpaque){
		"metadata": func(s *interim, _ *invertedIndexOpaque) { s.metaBuf.Grow(maxInterimBufCap + 1) },
		"scratch":  func(s *interim, _ *invertedIndexOpaque) { s.tmp0 = make([]byte, 0, maxInterimBufCap+1) },
		"builder":  func(_ *interim, inv *invertedIndexOpaque) { inv.builderBuf.Grow(maxInterimBufCap + 1) },
		"postings": func(_ *interim, inv *invertedIndexOpaque) {
			inv.Postings = make([]*roaring.Bitmap, 0, maxInterimPostingsCap+1)
		},
		"norms": func(_ *interim, inv *invertedIndexOpaque) {
			inv.freqNormsBacking = make([]interimFreqNorm, 0, maxInterimFreqNormsCap+1)
		},
		"locations": func(_ *interim, inv *invertedIndexOpaque) {
			inv.locsBacking = make([]interimLoc, 0, maxInterimLocsCap+1)
		},
	}
	for name, grow := range tests {
		t.Run(name, func(t *testing.T) {
			inv := &invertedIndexOpaque{}
			s := &interim{opaque: map[int]resetable{SectionInvertedTextIndex: inv}}
			if !s.shouldPool() {
				t.Fatal("empty interim should be reusable")
			}
			grow(s, inv)
			if s.shouldPool() {
				t.Fatal("oversized interim is eligible for the pool")
			}
			s.put(1, 1)
			if s.lastNumDocs != 0 || s.lastOutSize != 0 {
				t.Fatal("oversized interim took the pool return path")
			}
		})
	}
}

type interimResetProbe struct {
	err   error
	calls int
}

func (p *interimResetProbe) Configure(sectionConfig) {}
func (p *interimResetProbe) Reset() error {
	p.calls++
	return p.err
}

func TestInterimResetPreservesErrorsAndClearsDictKeys(t *testing.T) {
	wantErr := errors.New("reset failed")
	failed := &interimResetProbe{err: wantErr}
	succeeded := &interimResetProbe{}
	keys := []string{"term"}
	inv := &invertedIndexOpaque{DictKeys: [][]string{keys}}
	s := &interim{opaque: map[int]resetable{0: failed, 1: succeeded, 2: inv}}
	if err := s.reset(); err != wantErr || failed.calls != 1 || succeeded.calls != 1 || keys[0] != "" {
		t.Fatalf("reset returned %v, calls %d/%d, keys %q", err, failed.calls, succeeded.calls, keys)
	}
}

func TestSegmentDocNumbers(t *testing.T) {
	normal := newStatsTestSegment(t, newStatsTestDocument("a", ""), newStatsTestDocument("c", ""))
	empty := newStatsTestSegment(t, newStatsTestDocument("", ""))
	dict, err := empty.dictionary(blugeidx.IDFieldName)
	if err != nil || dict == nil || dict.fst == nil || dict.fst.Len() != 0 {
		t.Fatalf("fixture does not have an empty FST: %v, %v", dict, err)
	}
	for _, test := range []struct {
		name string
		seg  *SegmentBase
		ids  []string
		want []uint32
	}{
		{name: "no ID field", seg: &SegmentBase{fieldsMap: map[string]uint16{"body": 1}}, ids: []string{"a"}},
		{name: "empty FST", seg: empty, ids: []string{"a"}},
		{name: "empty input", seg: normal},
		{name: "hits and misses", seg: normal, ids: []string{"z", "c", "b", "a", "a"}, want: []uint32{0, 1}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := test.seg.DocNumbers(test.ids)
			if err != nil || !slices.Equal(got.ToArray(), test.want) {
				t.Fatalf("got %v, %v; want %v", got, err, test.want)
			}
		})
	}
}
