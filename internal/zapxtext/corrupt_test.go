package zap

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"testing"

	"github.com/RoaringBitmap/roaring/v2"
	bleveindex "github.com/blevesearch/bleve_index_api"
	"github.com/golang/snappy"

	"github.com/fy0/bluge/analysis"
	"github.com/fy0/bluge/internal/blugeidx"
	blugeseg "github.com/fy0/bluge/segment"
)

func makeCorruptionFixture(t testing.TB, count int) []byte {
	t.Helper()
	docs := make([]*blugeidx.Document, 0, count)
	for docNum := range count {
		id := []byte(fmt.Sprintf("doc-%d", docNum))
		idFreqs, _ := analysis.TokenFrequency(analysis.TokenStream{{Term: id}}, false, 0)
		bodyFreqs, _ := analysis.TokenFrequency(analysis.TokenStream{
			{Term: []byte("alpha"), End: 5, PositionIncr: 1},
			{Term: []byte("alpine"), Start: 6, End: 12, PositionIncr: 1},
			{Term: []byte("beta"), Start: 13, End: 17, PositionIncr: 1},
		}, true, 0)
		doc, err := blugeidx.NewDocument([]*blugeidx.Field{
			blugeidx.NewField("_id", id, bleveindex.IndexField|bleveindex.StoreField, 1, idFreqs, uint64(len(id))),
			blugeidx.NewField("body", []byte("alpha alpine beta"),
				bleveindex.IndexField|bleveindex.StoreField|bleveindex.DocValues|bleveindex.IncludeTermVectors, 3, bodyFreqs, 17),
		})
		if err != nil {
			t.Fatal(err)
		}
		docs = append(docs, doc)
	}
	sb, _, err := New(docs, nil, blugeseg.BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if _, err := sb.WriteTo(&output); err != nil {
		t.Fatal(err)
	}
	return output.Bytes()
}

func TestCorruptionFixtureRoundTrip(t *testing.T) {
	empty, err := LoadBytes(makeCorruptionFixture(t, 0))
	if err != nil || empty.Count() != 0 {
		t.Fatalf("empty segment: %v", err)
	}
	if _, err := empty.VisitDocValues(0, empty.Fields(), nil, nil); err != nil {
		t.Fatal(err)
	}
	noFields := bytes.NewBuffer([]byte{0})
	if err := persistFooter(0, 0, 0, DefaultChunkMode, 0, noFields); err != nil {
		t.Fatal(err)
	}
	if sb, err := LoadBytes(noFields.Bytes()); err != nil || sb.Count() != 0 || len(sb.Fields()) != 0 {
		t.Fatalf("empty segment with section index at zero: %v", err)
	}

	data := makeCorruptionFixture(t, impactMinPostings)
	if err := VerifyCRC(data); err != nil {
		t.Fatal(err)
	}
	for _, position := range []int{0, len(data) - 1} {
		mutated := bytes.Clone(data)
		mutated[position] ^= 1
		if err := VerifyCRC(mutated); err == nil {
			t.Fatalf("CRC accepted a changed byte at %d", position)
		}
	}
	if err := VerifyCRC(data[:FooterSize-1]); err == nil {
		t.Fatal("CRC accepted a truncated footer")
	}
	sb, err := LoadBytes(data)
	if err != nil || sb.Count() != impactMinPostings || len(sb.Fields()) != 2 {
		t.Fatalf("nonempty segment: %v", err)
	}
	var stored int
	if err := sb.VisitStoredFields(0, func(string, byte, []byte, []uint64) bool {
		stored++
		return true
	}); err != nil || stored != 2 {
		t.Fatalf("stored values: count=%d err=%v", stored, err)
	}
	if id, err := sb.DocID(0); err != nil || string(id) != "doc-0" {
		t.Fatalf("document ID: %q, %v", id, err)
	}
	var terms []string
	if _, err := sb.VisitDocValues(0, sb.Fields(), func(_ string, term []byte) {
		terms = append(terms, string(term))
	}, nil); err != nil || fmt.Sprint(terms) != "[alpha alpine beta]" {
		t.Fatalf("docvalues: %v, %v", terms, err)
	}
	itr := postingsListFor(t, sb, "body", "alpha").Iterator(true, true, true, nil).(*PostingsIterator)
	if _, impacts, found, err := itr.AdvanceShallow(0); err != nil || !found || len(impacts) == 0 {
		t.Fatalf("impacts: %v, %t, %v", impacts, found, err)
	}
	if post, err := itr.Next(); err != nil || post == nil || len(post.Locations()) != 1 {
		t.Fatalf("posting with locations: %v, %v", post, err)
	}
}

func TestCorruptSegmentFooterAndFieldIndex(t *testing.T) {
	data := makeCorruptionFixture(t, 2)
	sb, err := LoadBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	footer := len(data) - FooterSize
	_, fieldCountSize := binary.Uvarint(data[sb.sectionsIndexOffset:])
	firstAddress := sb.sectionsIndexOffset + uint64(fieldCountSize)
	firstField := binary.BigEndian.Uint64(data[firstAddress:])
	fieldReader := newMemUvarintReader(data[firstField:])
	for _, skip := range []uint64{3, 0, 0} {
		if _, err := fieldReader.ReadUvarint(); err != nil {
			t.Fatal(err)
		}
		if _, err := fieldReader.readBytes(skip); err != nil {
			t.Fatal(err)
		}
	}
	cases := map[string]func([]byte){
		"document count":  func(b []byte) { binary.BigEndian.PutUint64(b[footer:], 1<<32) },
		"stored index":    func(b []byte) { binary.BigEndian.PutUint64(b[footer+8:], math.MaxUint64) },
		"truncated index": func(b []byte) { binary.BigEndian.PutUint64(b[footer+8:], uint64(footer-1)) },
		"section index":   func(b []byte) { binary.BigEndian.PutUint64(b[footer+16:], uint64(footer)) },
		"chunk mode":      func(b []byte) { binary.BigEndian.PutUint32(b[footer+24:], 0) },
		"version":         func(b []byte) { b[len(b)-5] ^= 1 },
		"field count":     func(b []byte) { b[sb.sectionsIndexOffset] = 0x7f },
		"field address":   func(b []byte) { binary.BigEndian.PutUint64(b[firstAddress:], math.MaxUint64) },
		"field name":      func(b []byte) { b[firstField] = 0x7f },
		"section type": func(b []byte) {
			binary.BigEndian.PutUint16(b[firstField+uint64(fieldReader.C):], NumSections)
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			bad := bytes.Clone(data)
			mutate(bad)
			if _, err := LoadBytes(bad); err == nil {
				t.Fatal("accepted corrupt segment")
			}
		})
	}
	for _, length := range []int{0, FooterSize - 1, len(data) - 1} {
		if _, err := LoadBytes(data[:length]); err == nil {
			t.Fatalf("accepted truncated segment of %d bytes", length)
		}
	}
}

func TestCorruptStoredBlocks(t *testing.T) {
	for name, raw := range map[string][]byte{
		"header length": {99},
		"record offset": {1, 99},
		"meta length":   {1, 1, 99},
		"field ID":      {1, 4, 3, 99, 0, 0},
		"value offset":  {1, 4, 3, 0, 99, 0},
		"value length":  {1, 4, 3, 0, 0, 99},
	} {
		t.Run(name, func(t *testing.T) {
			compressed := snappy.Encode(nil, raw)
			sb := &SegmentBase{
				mem: binary.BigEndian.AppendUint64(compressed, 0), numDocs: 1,
				storedIndexOffset: uint64(len(compressed)), fieldsInv: []string{"_id"},
			}
			if err := sb.VisitStoredFields(0, discardStoredField); err == nil {
				t.Fatal("stored fields accepted corrupt block")
			}
			if _, err := sb.DocID(0); err == nil {
				t.Fatal("DocID accepted corrupt block")
			}
		})
	}
	compressed := snappy.Encode(nil, []byte{1, 0})
	sb := &SegmentBase{mem: binary.BigEndian.AppendUint64(compressed, math.MaxUint64),
		numDocs: 1, storedIndexOffset: uint64(len(compressed))}
	if _, _, err := sb.storedBlockBounds(0); err == nil {
		t.Fatal("accepted corrupt stored block start")
	}
}

func TestCorruptDictionary(t *testing.T) {
	data := makeCorruptionFixture(t, 2)
	sb, err := LoadBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	field := sb.fieldsMap["body"] - 1
	dictAddr, err := sb.dictionaryLocation(sb.fieldsSectionsMap[field][SectionInvertedTextIndex])
	if err != nil {
		t.Fatal(err)
	}
	length, size := binary.Uvarint(sb.mem[dictAddr:])
	rootOffset := dictAddr + uint64(size) + length - 8
	sb.fieldsSectionsMap[field][SectionInvertedTextIndex] = uint64(len(sb.mem))
	if _, err := sb.Dictionary("body"); err == nil {
		t.Fatal("accepted out-of-bounds dictionary section")
	}
	binary.LittleEndian.PutUint64(data[rootOffset:], length)
	mutated, err := LoadBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mutated.Dictionary("body"); err == nil {
		t.Fatal("accepted out-of-bounds FST root")
	}
}

func TestCorruptDocValues(t *testing.T) {
	sb := &SegmentBase{mem: make([]byte, 17)}
	if _, err := sb.loadFieldDocValueReader("body", 8, 7); err == nil {
		t.Fatal("accepted reversed docvalue offsets")
	}
	binary.BigEndian.PutUint64(sb.mem[1:], 1)
	binary.BigEndian.PutUint64(sb.mem[9:], math.MaxUint64)
	if _, err := sb.loadFieldDocValueReader("body", 0, 17); err == nil {
		t.Fatal("accepted oversized chunk count")
	}
	binary.BigEndian.PutUint64(sb.mem[1:], math.MaxUint64)
	if _, err := sb.loadFieldDocValueReader("body", 0, 17); err == nil {
		t.Fatal("accepted oversized chunk offset table")
	}
	for name, data := range map[string][]byte{
		"document count":   binary.AppendUvarint(nil, 1<<60),
		"document delta":   {1, 0xff, 0xff},
		"snappy payload":   {1, 0, 1, 0x80},
		"value end offset": append([]byte{1, 0, 10}, snappy.Encode(nil, []byte{1})...),
	} {
		t.Run(name, func(t *testing.T) {
			reader := &docValueReader{dvDataEnd: uint64(len(data)), chunkOffsets: []uint64{uint64(len(data))}}
			sb := &SegmentBase{mem: data, numDocs: 1, fieldsMap: map[string]uint16{"body": 1},
				fieldsInv: []string{"body"}, fieldDvReaders: [][]*docValueReader{{reader}}}
			if _, err := sb.VisitDocValues(0, sb.Fields(), discardDocValue, nil); err == nil {
				t.Fatal("VisitDocValues swallowed corrupt docvalue error")
			}
			if err := reader.iterateAllDocValues(sb, func(uint64, []byte) error { return nil }); err == nil {
				t.Fatal("iterateAllDocValues accepted corrupt docvalues")
			}
		})
	}
}

func TestCorruptPostings(t *testing.T) {
	for _, mem := range [][]byte{
		{0, 0x80},
		binary.AppendUvarint([]byte{0, 0, 0, 0}, math.MaxUint64),
	} {
		sb := &SegmentBase{mem: mem}
		if err := (&PostingsList{sb: sb}).read(1, &Dictionary{sb: sb}); err == nil {
			t.Fatal("accepted corrupt postings header")
		}
	}
	for name, test := range map[string]struct {
		freq, loc []byte
		allPaths  bool
	}{
		"integer chunk count":  {binary.AppendUvarint(nil, 1<<60), nil, true},
		"integer chunk offset": {[]byte{1, 0x80}, nil, true},
		"frequency varint":     {rawIntStream([]byte{0x80}), nil, true},
		"norm varint":          {rawIntStream([]byte{2, 0x80}), nil, true},
		"location length":      {rawIntStream([]byte{3, 1}), rawIntStream(binary.AppendUvarint(nil, 1<<60)), true},
		"location field":       {rawIntStream([]byte{3, 1}), rawIntStream([]byte{5, 99, 0, 0, 0, 0}), false},
		"location array count": {rawIntStream([]byte{3, 1}), rawIntStream([]byte{5, 0, 0, 0, 0, 99}), false},
		"location varint":      {rawIntStream([]byte{3, 1}), rawIntStream([]byte{1, 0x80}), false},
	} {
		t.Run(name, func(t *testing.T) {
			postings := postingsWithStreams(test.freq, test.loc)
			if _, err := postings.iterator(true, true, true, nil).Next(); err == nil {
				t.Fatal("Next accepted corrupt posting")
			}
			if test.allPaths {
				if _, err := postings.iterator(true, true, true, nil).Advance(1); err == nil {
					t.Fatal("Advance accepted corrupt posting")
				}
				if _, _, _, _, _, err := postings.iterator(true, true, true, nil).nextBytes(); err == nil {
					t.Fatal("nextBytes accepted corrupt posting")
				}
			}
		})
	}
	const hugeFrequency = 1 << 60
	freqNorm := binary.AppendUvarint(nil, encodeFreqHasLocs(hugeFrequency, true))
	postings := postingsWithStreams(rawIntStream(append(freqNorm, 1)), rawIntStream([]byte{5, 0, 1, 0, 5, 0}))
	if post, err := postings.iterator(true, true, true, nil).Next(); err != nil || post == nil || post.Frequency() != hugeFrequency || len(post.Locations()) != 1 {
		t.Fatalf("allocation must be bounded by location bytes, not frequency: %v, %v", post, err)
	}
}

func TestPostingBitmapRunBounds(t *testing.T) {
	bitmap := roaring.New()
	bitmap.AddRange(1, 129)
	bitmap.RunOptimize()
	encoded, err := bitmap.ToBytes()
	if err != nil {
		t.Fatal(err)
	}
	read := func() error {
		mem := binary.AppendUvarint([]byte{0, 0, 0, 0}, uint64(len(encoded)))
		sb := &SegmentBase{mem: append(mem, encoded...), numDocs: 1 << 16, chunkMode: DefaultChunkMode}
		return (&PostingsList{sb: sb}).read(1, &Dictionary{sb: sb})
	}
	if err := read(); err != nil {
		t.Fatal(err)
	}
	binary.LittleEndian.PutUint16(encoded[len(encoded)-4:], math.MaxUint16)
	if err := read(); err == nil {
		t.Fatal("accepted overflowing roaring run")
	}
}

func TestMemoryVarintReaderBounds(t *testing.T) {
	reader := newMemUvarintReader([]byte{0x80})
	if _, err := reader.ReadUvarint(); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated varint: %v", err)
	}
	for _, count := range []int{-1, 2} {
		if err := reader.SkipBytes(count); err == nil || reader.Len() != 1 {
			t.Fatalf("skip outside input: %v, remaining %d", err, reader.Len())
		}
	}
}

func rawIntStream(data []byte) []byte {
	stream := binary.AppendUvarint([]byte{1}, uint64(len(data)+1))
	return append(append(stream, intChunkRaw), data...)
}

func postingsWithStreams(freq, loc []byte) *PostingsList {
	mem := append([]byte{0}, freq...)
	var locOffset uint64
	if len(loc) != 0 {
		locOffset = uint64(len(mem))
		mem = append(mem, loc...)
	}
	return &PostingsList{sb: &SegmentBase{mem: mem, numDocs: 2, fieldsInv: []string{"body"}},
		freqOffset: 1, locOffset: locOffset, postings: roaring.BitmapOf(0, 1), chunkSize: 2}
}

func discardStoredField(string, byte, []byte, []uint64) bool { return true }

func discardDocValue(string, []byte) {}

func FuzzLoadBytesAndRead(f *testing.F) {
	data := makeCorruptionFixture(f, impactMinPostings)
	f.Add(data)
	f.Add(makeCorruptionFixture(f, 0))
	f.Add(bytes.Clone(data[:len(data)-1]))
	bad := bytes.Clone(data)
	bad[len(bad)-1] ^= 1
	f.Add(bad)
	bad = bytes.Clone(data)
	bad[0] = 0xff
	f.Add(bad)
	f.Fuzz(func(_ *testing.T, data []byte) {
		_ = VerifyCRC(data)
		sb, err := LoadBytes(data)
		if err != nil {
			return
		}
		fields := sb.Fields()
		for docNum := range min(sb.Count(), 2) {
			_ = sb.VisitStoredFields(docNum, discardStoredField)
			_, _ = sb.DocID(docNum)
			_, _ = sb.VisitDocValues(docNum, fields, discardDocValue, nil)
		}
		for _, field := range fields {
			dict, err := sb.Dictionary(field)
			if err != nil {
				continue
			}
			entries := dict.AutomatonIterator(nil, nil, nil)
			for range 4 {
				entry, err := entries.Next()
				if err != nil || entry == nil {
					break
				}
				list, err := dict.PostingsList([]byte(entry.Term), nil, nil)
				if err != nil {
					continue
				}
				itr := list.Iterator(true, true, true, nil).(*PostingsIterator)
				_, _, _, _ = itr.AdvanceShallow(0)
				if post, err := itr.Next(); err == nil && post != nil {
					_, _ = itr.Advance(post.Number() + 1)
				}
			}
		}
	})
}
