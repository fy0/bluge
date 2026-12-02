package index

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"strings"
	"testing"

	"github.com/RoaringBitmap/roaring/v2"

	"github.com/fy0/bluge/segment"
)

func TestCorruptSnapshotData(t *testing.T) {
	const epoch = 91
	const huge = 1 << 60
	snapshotBytes := func(payload []byte) []byte {
		return binary.BigEndian.AppendUint32(bytes.Clone(payload), crc32.ChecksumIEEE(payload))
	}
	config := defaultConfig()
	if !config.ValidateSnapshotCRC || config.ValidateSegmentCRC {
		t.Fatal("unexpected default CRC validation settings")
	}
	writer := &Writer{config: config}
	mismatch := snapshotBytes(binary.AppendUvarint([]byte{1}, huge))
	mismatch[len(mismatch)-1] ^= 1
	if err := writer.readSnapshotData(&Snapshot{epoch: epoch}, segment.NewDataBytes(mismatch)); err == nil || !strings.Contains(err.Error(), "CRC mismatch loading snapshot 91") {
		t.Fatalf("CRC must be checked before parsing: %v", err)
	}
	for _, validate := range []bool{true, false} {
		writer.config.ValidateSnapshotCRC = validate
		for length := range crcWidth {
			data := make([]byte, length)
			if err := writer.readSnapshotData(&Snapshot{epoch: epoch}, segment.NewDataBytes(data)); err == nil || !strings.Contains(err.Error(), "truncated snapshot 91") {
				t.Fatalf("CRC=%t, length=%d: %v", validate, length, err)
			}
		}
		cases := map[string][]byte{
			"segment count":   binary.AppendUvarint([]byte{1}, huge),
			"string length":   binary.AppendUvarint([]byte{1, 1}, huge),
			"bitmap length":   binary.AppendUvarint([]byte{1, 1, 1, 'x', 0, 0, 0, 3, 1}, huge),
			"short version":   {1, 1, 1, 'x', 0, 0, 0},
			"short string":    {1, 1, 4, 'x'},
			"short varint":    {1, 0x80},
			"trailing data":   {1, 0, 1},
			"varint overflow": append([]byte{1}, bytes.Repeat([]byte{0xff}, binary.MaxVarintLen64+1)...),
		}
		for name, payload := range cases {
			t.Run(fmt.Sprintf("%s/CRC=%t", name, validate), func(t *testing.T) {
				err := writer.readSnapshotData(&Snapshot{epoch: epoch}, segment.NewDataBytes(snapshotBytes(payload)))
				if err == nil || strings.Contains(err.Error(), "CRC mismatch") {
					t.Fatalf("expected parse error after valid CRC, got %v", err)
				}
			})
		}
	}
	valid := snapshotBytes([]byte{1, 0})
	valid[len(valid)-1] ^= 1
	if err := writer.readSnapshotData(&Snapshot{epoch: epoch}, segment.NewDataBytes(valid)); err != nil {
		t.Fatalf("CRC validation is disabled: %v", err)
	}
}

func TestOpenWithSegmentCRC(t *testing.T) {
	config := DefaultConfig(t.TempDir()).WithValidateSegmentCRC(true)
	writer, err := OpenWriter(config)
	if err != nil {
		t.Fatal(err)
	}
	updateOneDoc(t, writer, "one")
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	writer, err = OpenWriter(config)
	if err != nil {
		t.Fatalf("open writer with valid CRC: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	reader, err := OpenReader(config)
	if err != nil {
		t.Fatalf("open reader with valid CRC: %v", err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}

	directory := config.DirectoryFunc()
	ids, err := directory.List(ItemKindSegment)
	if err != nil || len(ids) != 1 {
		t.Fatalf("expected one segment, got %v: %v", ids, err)
	}
	id := ids[0]
	data, closer, err := directory.Load(ItemKindSegment, id)
	if err != nil {
		t.Fatal(err)
	}
	encoded, readErr := data.Read(0, data.Len())
	encoded = bytes.Clone(encoded)
	if err := closer.Close(); err != nil {
		t.Fatal(err)
	}
	if readErr != nil || len(encoded) == 0 {
		t.Fatalf("failed reading segment: %v", readErr)
	}
	encoded[len(encoded)-1] ^= 1
	if err := directory.Persist(ItemKindSegment, id, directoryWriteFunc(bytes.NewReader(encoded).WriteTo), nil); err != nil {
		t.Fatal(err)
	}
	assertCRCError := func(err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("segment %d", id)) ||
			!strings.Contains(err.Error(), "CRC mismatch") {
			t.Fatalf("expected CRC error for segment %d, got %v", id, err)
		}
	}
	writer, err = OpenWriter(config)
	if writer != nil {
		_ = writer.Close()
	}
	assertCRCError(err)
	reader, err = OpenReader(config)
	if reader != nil {
		_ = reader.Close()
	}
	assertCRCError(err)
	reader, err = OpenReader(config.WithValidateSegmentCRC(false))
	if err != nil {
		t.Fatalf("open reader with CRC validation disabled: %v", err)
	}
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
}

type corruptSegmentDirectory struct {
	Directory
	closer io.Closer
}

func (d corruptSegmentDirectory) Load(string, uint64) (*segment.Data, io.Closer, error) {
	return segment.NewDataBytes([]byte{0}), d.closer, nil
}

func TestLoadSegmentValidationHook(t *testing.T) {
	const id = 27
	writer := &Writer{config: defaultConfig().WithValidateSegmentCRC(true)}
	closed := false
	writer.directory = corruptSegmentDirectory{closer: closerFunc(func() error {
		closed = true
		return nil
	})}
	loadErr := errors.New("custom loader error")
	plugin := &SegmentPlugin{Load: func(*segment.Data) (segment.Segment, error) { return nil, loadErr }}
	if _, err := writer.loadSegment(id, plugin); !errors.Is(err, loadErr) || !closed {
		t.Fatalf("optional hook must not prevent custom loading: closed=%t, err=%v", closed, err)
	}
	closed = false
	validateErr := errors.New("custom validation error")
	plugin.Validate = func(*segment.Data) error { return validateErr }
	if _, err := writer.loadSegment(id, plugin); !errors.Is(err, validateErr) || !closed {
		t.Fatalf("validation failure must be wrapped and release the data: closed=%t, err=%v", closed, err)
	}
	deleted := roaring.BitmapOf(2)
	seg := &segmentSnapshot{id: id, deleted: deleted, segment: &segmentWrapper{Segment: &stubCountSegment{count: 2}}}
	if err := validateSnapshotDeleted(seg); err == nil {
		t.Fatal("accepted out-of-bounds deleted document ID")
	}
}

type stubCountSegment struct {
	segment.Segment
	count uint64
}

func (s *stubCountSegment) Count() uint64 { return s.count }

func TestBatchRejectsNilDocument(t *testing.T) {
	writer, err := OpenWriter(InMemoryOnlyConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()

	batch := NewBatch()
	batch.Insert(nil)
	if err := writer.Batch(batch); err == nil || !strings.Contains(err.Error(), "nil document") {
		t.Fatalf("expected nil document error, got %v", err)
	}
}
