// Copyright (c) 2026 The Bluge Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0

package zapxbluge

import (
	"slices"
	"testing"

	"github.com/RoaringBitmap/roaring/v2"
	bleveindex "github.com/blevesearch/bleve_index_api"

	blugeseg "github.com/fy0/bluge/segment"

	"github.com/fy0/bluge/analysis"
	"github.com/fy0/bluge/internal/blugeidx"
)

type exporterTestDocument struct {
	native   *blugeidx.Document
	exported bool
}

func (*exporterTestDocument) Analyze() {}

func (*exporterTestDocument) EachField(blugeseg.VisitField) {
	panic("native exporter should bypass segment field iteration")
}

func (d *exporterTestDocument) ToBlugeIndexDocument() (*blugeidx.Document, error) {
	d.exported = true
	return d.native, nil
}

func TestNewPrefersNativeDocumentExporter(t *testing.T) {
	idFrequencies, _ := analysis.TokenFrequency(analysis.TokenStream{
		&analysis.Token{Term: []byte("1"), PositionIncr: 1},
	}, false, 0)
	bodyFrequencies, _ := analysis.TokenFrequency(analysis.TokenStream{
		&analysis.Token{Term: []byte("alpha"), PositionIncr: 1},
	}, false, 0)
	native, err := blugeidx.NewDocument([]*blugeidx.Field{
		blugeidx.NewField("_id", []byte("1"),
			bleveindex.IndexField|bleveindex.StoreField|bleveindex.DocValues,
			1, idFrequencies, 1),
		blugeidx.NewField("body", []byte("alpha"), bleveindex.IndexField,
			1, bodyFrequencies, 5),
	})
	if err != nil {
		t.Fatal(err)
	}
	document := &exporterTestDocument{native: native}
	segment, _, err := New([]blugeseg.Document{document}, nil, blugeseg.BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !document.exported {
		t.Fatal("expected native exporter to be used")
	}
	if segment.Count() != 1 {
		t.Fatalf("expected one document, got %d", segment.Count())
	}
}

type adapterTestTerm struct{ field, value string }

func (t adapterTestTerm) Field() string { return t.field }
func (t adapterTestTerm) Term() []byte  { return []byte(t.value) }

func matchingTermTestDoc(t *testing.T, id, field, value string) blugeseg.Document {
	t.Helper()
	var fields []*blugeidx.Field
	for _, term := range []adapterTestTerm{{blugeidx.IDFieldName, id}, {field, value}} {
		freqs, _ := analysis.TokenFrequency(analysis.TokenStream{{Term: term.Term(), PositionIncr: 1}}, false, 0)
		fields = append(fields, blugeidx.NewField(term.field, term.Term(), bleveindex.IndexField, 1, freqs, uint64(len(term.value))))
	}
	doc, err := blugeidx.NewDocument(fields)
	if err != nil {
		t.Fatal(err)
	}
	return &exporterTestDocument{native: doc}
}

func TestLiveTermCountAfterDeletesAndIntersection(t *testing.T) {
	seg, _, err := New([]blugeseg.Document{
		matchingTermTestDoc(t, "a", "color", "red"),
		matchingTermTestDoc(t, "b", "color", "red"),
		matchingTermTestDoc(t, "c", "color", "red"),
		matchingTermTestDoc(t, "d", "color", "blue"),
	}, nil, blugeseg.BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	d, err := seg.Dictionary("color")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var list blugeseg.PostingsList
	var it blugeseg.PostingsIterator
	for _, tc := range []struct {
		term string
		drop *roaring.Bitmap
		want uint64
	}{
		{"red", roaring.BitmapOf(1, 3), 2}, {"blue", roaring.BitmapOf(3), 0},
		{"red", roaring.BitmapOf(0, 1, 2), 0}, {"absent", nil, 0},
		{"blue", nil, 1}, {"red", nil, 3},
	} {
		list, err = d.PostingsList([]byte(tc.term), tc.drop, list)
		if err != nil {
			t.Fatal(err)
		}
		it, err = list.Iterator(true, true, false, it)
		if err != nil {
			t.Fatal(err)
		}
		p := it.(*postingsIteratorAdapter)
		if p.ActualBitmap() != nil {
			p.ReplaceActual(roaring.New())
		}
		if p.LiveTermCount() != tc.want || p.Count() != list.Count() || p.Empty() != (tc.want == 0) {
			t.Fatalf("%s: count %d, list %d, want %d", tc.term, p.Count(), list.Count(), tc.want)
		}
	}
}

func TestDocsMatchingTerms(t *testing.T) {
	docs := []blugeseg.Document{
		matchingTermTestDoc(t, "a", "color", "red"),
		matchingTermTestDoc(t, "b", "color", "blue"),
		matchingTermTestDoc(t, "c", "shape", "round"),
	}
	seg, _, err := New(docs, nil, blugeseg.BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name  string
		terms []blugeseg.Term
		want  []uint32
	}{
		{name: "empty"},
		{name: "only identifiers", terms: []blugeseg.Term{
			adapterTestTerm{blugeidx.IDFieldName, "b"}, adapterTestTerm{blugeidx.IDFieldName, "z"},
		}, want: []uint32{1}},
		{name: "mixed fields", terms: []blugeseg.Term{adapterTestTerm{"color", "red"}, adapterTestTerm{"color", "blue"},
			adapterTestTerm{"color", "missing"}, adapterTestTerm{"shape", "round"}, adapterTestTerm{blugeidx.IDFieldName, "b"}},
			want: []uint32{0, 1, 2}},
		{name: "missing field", terms: []blugeseg.Term{adapterTestTerm{"missing", "red"}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := seg.DocsMatchingTerms(test.terms)
			if err != nil || !slices.Equal(got.ToArray(), test.want) {
				t.Fatalf("got %v, %v; want %v", got, err, test.want)
			}
		})
	}
}
