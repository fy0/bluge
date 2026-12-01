package bluge

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"testing"

	"github.com/RoaringBitmap/roaring/v2"

	"github.com/fy0/bluge/index"
	"github.com/fy0/bluge/index/mergeplan"
	"github.com/fy0/bluge/internal/zapxbluge"
	"github.com/fy0/bluge/segment"
)

func readerBatchConfig() Config {
	config := InMemoryOnlyConfig()
	config.indexConfig.MinSegmentsForInMemoryMerge = math.MaxInt
	config.indexConfig.MergePlanOptions.CalcBudget = func(int64, int64, *mergeplan.Options) int { return math.MaxInt }
	return config
}

func openBatchReader(t *testing.T, w *Writer) *Reader {
	t.Helper()
	r, err := w.Reader()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Error(err)
		}
	})
	return r
}

func insertBatchDocuments(t *testing.T, w *Writer, docs ...*Document) {
	t.Helper()
	if err := w.InsertMany(docs); err != nil {
		t.Fatal(err)
	}
}

type readerBatchProbeSegment struct {
	segment.Segment
	storedErr, valuesErr error
}

func (s *readerBatchProbeSegment) VisitStoredFields(number uint64, visitor segment.StoredFieldVisitor) error {
	if s.storedErr != nil {
		return s.storedErr
	}
	return s.Segment.VisitStoredFields(number, visitor)
}

func (s *readerBatchProbeSegment) DocumentValueReader(fields []string) (segment.DocumentValueReader, error) {
	if s.valuesErr != nil {
		return readerBatchValueError{s.valuesErr}, nil
	}
	return s.Segment.DocumentValueReader(fields)
}

func (s *readerBatchProbeSegment) DocsMatchingTerms(terms []segment.Term) (*roaring.Bitmap, error) {
	if len(terms) == 0 {
		return nil, errors.New("unexpected lookup for empty terms")
	}
	return s.Segment.DocsMatchingTerms(terms)
}

type readerBatchValueError struct{ err error }

func (v readerBatchValueError) VisitDocumentValues(_ uint64, visitor segment.DocumentValueVisitor) error {
	visitor(_idField, []byte("partial"))
	return v.err
}

func batchIDProbeConfig(storedErr, valuesErr error) Config {
	config := readerBatchConfig()
	wrap := func(s segment.Segment) segment.Segment {
		return &readerBatchProbeSegment{s, storedErr, valuesErr}
	}
	config.indexConfig = config.indexConfig.WithSegmentPlugin(&index.SegmentPlugin{
		Type: zapxbluge.Type, Version: zapxbluge.Version, Merge: zapxbluge.Merge, Validate: zapxbluge.Validate,
		New: func(docs []segment.Document, norm func(string, int) float32, opts segment.BuildOptions) (segment.Segment, uint64, error) {
			s, size, err := zapxbluge.New(docs, norm, opts)
			return wrap(s), size, err
		},
		Load: func(data *segment.Data) (segment.Segment, error) {
			s, err := zapxbluge.Load(data)
			return wrap(s), err
		},
	})
	return config
}

func batchMatchDoc(id string) *Document {
	return NewDocument(id).AddField(NewKeywordField("kind", "match"))
}

func assertBatchSearchIDs(t *testing.T, r *Reader, numbers map[Identifier]uint64) {
	t.Helper()
	query := NewTermQuery("match").SetField("kind")
	ctx := context.Background()
	ids, err := r.vectorFilterIDs(ctx, query)
	if err != nil || len(ids) != len(numbers) {
		t.Fatalf("vector filter IDs: %v, %v; want %v", ids, err, numbers)
	}
	for id := range numbers {
		if _, ok := ids[id]; !ok {
			t.Errorf("vector filter did not resolve %q", id)
		}
	}
	hits, err := r.HybridSearch(ctx, NewHybridSearchRequest(query, nil))
	if err != nil || len(hits) != len(numbers) {
		t.Fatalf("hybrid hits: %v, %v; want %v", hits, err, numbers)
	}
	for _, hit := range hits {
		want, ok := numbers[hit.ID]
		if !ok || !hit.HasNumber || hit.Number != want {
			t.Errorf("hybrid hit %+v does not match %v", hit, numbers)
		}
	}
}

func TestReaderBatchIDsPreferDocValues(t *testing.T) {
	w := textTestWriter(t, batchIDProbeConfig(errors.New("unexpected stored field read"), nil))
	insertBatchDocuments(t, w, batchMatchDoc("first"), batchMatchDoc("second"))
	assertBatchSearchIDs(t, openBatchReader(t, w), map[Identifier]uint64{"first": 0, "second": 1})
}

func TestReaderBatchIDsDoNotFallBackOnDocValueError(t *testing.T) {
	wantErr := errors.New("doc values failed")
	w := textTestWriter(t, batchIDProbeConfig(nil, wantErr))
	insertBatchDocuments(t, w, batchMatchDoc("zero"))
	r := openBatchReader(t, w)
	query := NewTermQuery("match").SetField("kind")
	if _, err := r.vectorFilterIDs(context.Background(), query); err != wantErr {
		t.Fatalf("got %v, want original DocValues error", err)
	}
	if _, err := r.HybridSearch(context.Background(), NewHybridSearchRequest(query, nil)); err != wantErr {
		t.Fatalf("got %v, want original DocValues error", err)
	}
}

func assertIDValueCalls(t *testing.T, seg index.SegmentSnapshot, number uint64, want int) {
	t.Helper()
	dvr, err := seg.(snapshotSegmentAccess).Segment().DocumentValueReader([]string{_idField})
	if err != nil {
		t.Fatal(err)
	}
	var calls int
	err = dvr.VisitDocumentValues(number, func(string, []byte) { calls++ })
	if err != nil || calls != want {
		t.Fatalf("DocValues fixture for %d: got %d callbacks and %v, want %d callbacks", number, calls, err, want)
	}
}

func TestReaderBatchIDsFallBackToStored(t *testing.T) {
	w := textTestWriter(t, readerBatchConfig())
	const rawID = "left\xffright"
	storedOnly := batchMatchDoc("stored-only")
	(*storedOnly)[0] = NewKeywordField(_idField, "stored-only").StoreValue()
	insertBatchDocuments(t, w, storedOnly)
	insertBatchDocuments(t, w, batchMatchDoc(rawID), batchMatchDoc("normal"))
	r := openBatchReader(t, w)
	segments := r.reader.Segments()
	if len(segments) != 2 {
		t.Fatalf("expected two segments, got %d", len(segments))
	}
	assertIDValueCalls(t, segments[0], 0, 0)
	assertIDValueCalls(t, segments[1], 0, 2)
	assertIDValueCalls(t, segments[1], 1, 1)
	assertBatchSearchIDs(t, r, map[Identifier]uint64{"stored-only": 0, rawID: 1, "normal": 2})
	numbers := []uint64{2, 0, 1, 0, 2}
	want := []string{"normal", "stored-only", rawID, "stored-only", "normal"}
	if ids, err := r.reader.DocumentIDs(numbers); err != nil || !slices.Equal(ids, want) {
		t.Fatalf("DocumentIDs returned %q, %v; want %q", ids, err, want)
	}
}

func buildMergedBatchFixture(docs []segment.Document, norm func(string, int) float32,
	opts segment.BuildOptions) (segment.Segment, uint64, error) {
	sources := make([]segment.Segment, len(docs))
	for pos := range docs {
		var err error
		sources[pos], _, err = zapxbluge.New(docs[pos:pos+1], norm, opts)
		if err != nil {
			return nil, 0, err
		}
	}
	var buf bytes.Buffer
	merger := zapxbluge.Merge(sources, make([]*roaring.Bitmap, len(sources)), 0, opts)
	if _, err := merger.WriteTo(&buf, nil); err != nil {
		return nil, 0, err
	}
	merged, err := zapxbluge.Load(segment.NewDataBytes(buf.Bytes()))
	return merged, uint64(buf.Len()), err
}

func TestReaderBatchIDsFallBackAfterMerge(t *testing.T) {
	config := readerBatchConfig()
	config.indexConfig = config.indexConfig.WithSegmentPlugin(&index.SegmentPlugin{
		Type: zapxbluge.Type, Version: zapxbluge.Version, New: buildMergedBatchFixture,
		Load: zapxbluge.Load, Merge: zapxbluge.Merge, Validate: zapxbluge.Validate,
	})
	w := textTestWriter(t, config)
	storedOnly := batchMatchDoc("stored-only")
	(*storedOnly)[0] = NewKeywordField(_idField, "stored-only").StoreValue()
	insertBatchDocuments(t, w, batchMatchDoc("lost-doc-values"), storedOnly)
	r := openBatchReader(t, w)
	segments := r.reader.Segments()
	if len(segments) != 1 {
		t.Fatalf("expected one merged segment, got %d", len(segments))
	}
	assertIDValueCalls(t, segments[0], 0, 0)
	assertIDValueCalls(t, segments[0], 1, 0)
	assertBatchSearchIDs(t, r, map[Identifier]uint64{"lost-doc-values": 0, "stored-only": 1})
}

func TestReaderBatchVirtualIdentifier(t *testing.T) {
	for _, stored := range []bool{false, true} {
		t.Run(fmt.Sprintf("stored=%t", stored), func(t *testing.T) {
			virtual := NewKeywordField(_idField, "virtual")
			want := "physical"
			if stored {
				virtual.StoreValue()
				want = "virtual"
			}
			w := textTestWriter(t, readerBatchConfig().WithVirtualField(virtual))
			doc := batchMatchDoc("physical")
			(*doc)[0] = NewKeywordField(_idField, "physical").StoreValue()
			insertBatchDocuments(t, w, doc)
			insertBatchDocuments(t, w, batchMatchDoc("with-doc-values"))
			r := openBatchReader(t, w)
			wantSecond := "with-doc-values"
			if stored {
				wantSecond = "virtual"
			}
			wantIDs := []string{want, wantSecond}
			if ids, err := r.reader.DocumentIDs([]uint64{0, 1}); err != nil || !slices.Equal(ids, wantIDs) {
				t.Fatalf("virtual identifier results: %q, %v; want %q", ids, err, wantIDs)
			}
		})
	}
}

func TestReaderBatchStoredFields(t *testing.T) {
	config := readerBatchConfig().WithVirtualField(NewKeywordField("virtual", "marker").StoreValue())
	w := textTestWriter(t, config)
	docs := make([]*Document, 35)
	for pos := range docs {
		docs[pos] = NewDocument(fmt.Sprintf("doc-%02d", pos)).AddField(NewKeywordField("body", "body value").StoreValue())
	}
	insertBatchDocuments(t, w, docs[:33]...)
	insertBatchDocuments(t, w, docs[33:]...)
	if err := w.Delete(Identifier("doc-01")); err != nil {
		t.Fatal(err)
	}
	r := openBatchReader(t, w)
	if len(r.reader.Segments()) != 2 {
		t.Fatal("fixture needs two segments")
	}
	assertBatchStoredNumbers(t, r)
	assertBatchStoredByID(t, r)
}

func assertBatchStoredNumbers(t *testing.T, r *Reader) {
	t.Helper()
	numbers := []uint64{34, 31, 0, 32, 1}
	gotIDs := make(map[uint64]string)
	var gotPhysicalOrder []uint64
	virtual := make(map[uint64]bool)
	err := r.VisitStoredFieldsBatch(numbers, func(number uint64, field string, value []byte) bool {
		if field == "virtual" {
			virtual[number] = string(value) == "marker"
			return number != 31
		}
		if !virtual[number] {
			t.Errorf("physical field arrived before virtual field for doc %d", number)
		}
		if field == _idField {
			gotIDs[number] = string(value)
			gotPhysicalOrder = append(gotPhysicalOrder, number)
		}
		return true
	})
	wantIDs := map[uint64]string{0: "doc-00", 1: "doc-01", 32: "doc-32", 34: "doc-34"}
	if err != nil || len(virtual) != 5 || !maps.Equal(gotIDs, wantIDs) ||
		!slices.Equal(gotPhysicalOrder, []uint64{0, 1, 32, 34}) || !slices.Equal(numbers, []uint64{34, 31, 0, 32, 1}) {
		t.Fatalf("got IDs %v, physical order %v, virtual %v, inputs %v, error %v", gotIDs, gotPhysicalOrder, virtual, numbers, err)
	}
}

func assertBatchStoredByID(t *testing.T, r *Reader) {
	t.Helper()
	var got []Identifier
	ids := []Identifier{"doc-34", "doc-01", "missing", "doc-32", "doc-31", "doc-00", "doc-31"}
	err := r.VisitStoredFieldsByIDs(ids, func(id Identifier, field string, value []byte) bool {
		if field == _idField {
			if id != Identifier(value) {
				t.Errorf("callback ID %q does not match stored value %q", id, value)
			}
			got = append(got, id)
			return id != "doc-00"
		}
		if id == "doc-00" && field == "body" {
			t.Error("visitor returned false but still received the body")
		}
		return true
	})
	want := []Identifier{"doc-00", "doc-31", "doc-32", "doc-34"}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("got %v, %v; want %v", got, err, want)
	}
}

func TestReaderBatchDocumentNumberBounds(t *testing.T) {
	w := textTestWriter(t, readerBatchConfig())
	empty := openBatchReader(t, w)
	if err := empty.VisitStoredFieldsBatch(nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := empty.VisitStoredFieldsByIDs([]Identifier{"missing"}, nil); err != nil {
		t.Fatal(err)
	}
	if ids, err := empty.reader.DocumentIDs(nil); err != nil || len(ids) != 0 {
		t.Fatalf("empty identifier request: %q, %v", ids, err)
	}
	insertBatchDocuments(t, w, NewDocument("zero"))
	r := openBatchReader(t, w)
	for _, test := range []struct {
		reader  *Reader
		numbers []uint64
	}{
		{empty, []uint64{0}}, {r, []uint64{0, 1}}, {r, []uint64{math.MaxUint64}},
	} {
		err := test.reader.VisitStoredFieldsBatch(test.numbers, func(uint64, string, []byte) bool {
			t.Fatal("visitor called before number validation")
			return false
		})
		if err == nil {
			t.Fatalf("expected bounds error for %v", test.numbers)
		}
		if _, err := test.reader.reader.DocumentIDs(test.numbers); err == nil {
			t.Fatalf("expected identifier bounds error for %v", test.numbers)
		}
	}
}

type batchVectorHits []VectorHit

func (hits batchVectorHits) Search(string, []float32, int, Query) ([]VectorHit, error) {
	return hits, nil
}
func (hits batchVectorHits) Close() error { return nil }

func TestReaderHybridVectorHitNumbers(t *testing.T) {
	w := textTestWriter(t, readerBatchConfig())
	insertBatchDocuments(t, w, batchMatchDoc("text"), NewDocument("numbered"), NewDocument("unnumbered"))
	r := openBatchReader(t, w).vectorView(batchVectorHits{
		{ID: "text", Score: 3}, {ID: "numbered", Score: 2, Number: 1, HasNumber: true}, {ID: "unnumbered", Score: 1, Number: 2},
	})
	query := NewTermQuery("match").SetField("kind")
	request := NewHybridSearchRequest(query, NewVectorSearchRequest("vector", []float32{1, 0}))
	hits, err := r.HybridSearch(context.Background(), request)
	if err != nil || len(hits) != 3 {
		t.Fatalf("got %v, %v; want three hits", hits, err)
	}
	for _, hit := range hits {
		want, ok := map[Identifier]uint64{"text": 0, "numbered": 1}[hit.ID]
		if hit.HasNumber != ok || hit.Number != want {
			t.Errorf("hit %q: got (%d, %t), want (%d, %t)", hit.ID, hit.Number, hit.HasNumber, want, ok)
		}
	}
}

func TestReaderHybridRejectsEmptyID(t *testing.T) {
	w := textTestWriter(t, readerBatchConfig())
	insertBatchDocuments(t, w, batchMatchDoc(""))
	r := openBatchReader(t, w)
	query := NewTermQuery("match").SetField("kind")
	if _, err := r.HybridSearch(context.Background(), NewHybridSearchRequest(query, nil)); !errors.Is(err, ErrHybridInvalidRequest) {
		t.Fatalf("got %v, want ErrHybridInvalidRequest", err)
	}
}

func TestReaderBatchInsertPreservesDeletesAndSupportsUpdates(t *testing.T) {
	w := textTestWriter(t, batchIDProbeConfig(nil, nil))
	insertBatchDocuments(t, w, NewDocument("deleted"), NewDocument("replace"), NewDocument("remove"))
	if err := w.Delete(Identifier("deleted")); err != nil {
		t.Fatal(err)
	}
	insertBatchDocuments(t, w, NewDocument("added-1"), NewDocument("added-2"))
	updated := NewDocument("replace").AddField(NewKeywordField("body", "updated").StoreValue())
	if err := w.Update(Identifier("replace"), updated); err != nil {
		t.Fatal(err)
	}
	if err := w.Delete(Identifier("remove")); err != nil {
		t.Fatal(err)
	}
	r := openBatchReader(t, w)
	if count, err := r.Count(); err != nil || count != 3 {
		t.Fatalf("got count %d, %v; want 3", count, err)
	}
	got := make(map[Identifier]string)
	ids := []Identifier{"deleted", "replace", "remove", "added-1", "added-2"}
	err := r.VisitStoredFieldsByIDs(ids, func(id Identifier, _ string, value []byte) bool {
		got[id] += string(value)
		return true
	})
	want := map[Identifier]string{"replace": "replaceupdated", "added-1": "added-1", "added-2": "added-2"}
	if err != nil || !maps.Equal(got, want) {
		t.Fatalf("got %v, %v; want %v", got, err, want)
	}
}
