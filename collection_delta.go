package bluge

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"path/filepath"

	"github.com/fy0/bluge/internal/fsatomic"
)

const (
	collectionDeltaPrefix    = "delta-"
	collectionDeltaSuffix    = ".log"
	collectionDeltaHeader    = "BCDL\x01\x00\x00\x00"
	collectionDeltaFrameHead = 8
)

func collectionDeltaPath(dir string, generation uint64) string {
	return filepath.Join(dir, fmt.Sprintf(collectionDeltaPrefix+"%020d"+collectionDeltaSuffix, generation))
}

func collectionDeltaPayloadSize(records []VectorRecord) int64 {
	size := int64(4)
	for _, rec := range records {
		size += 12 + int64(len(rec.ID)) + int64(len(rec.Revision)) + 4*int64(len(rec.Vector))
		if size > maxVectorBlobSize {
			return size
		}
	}
	return size
}

func (c *Collection) deltaFits(g collectionGenerationState, records []VectorRecord, size int64) bool {
	writeSize := size + collectionDeltaFrameHead
	if g.DeltaLength == 0 {
		writeSize += int64(len(collectionDeltaHeader))
	}
	return size <= maxVectorBlobSize && len(records) <= c.config.DeltaMaxRecords-g.DeltaRecords &&
		writeSize <= c.config.DeltaMaxBytes-g.DeltaLength
}

func encodeCollectionDelta(records []VectorRecord, size int64) []byte {
	frame := make([]byte, collectionDeltaFrameHead, int(size)+collectionDeltaFrameHead)
	frame = binary.LittleEndian.AppendUint32(frame, uint32(len(records)))
	for _, rec := range records {
		frame = binary.LittleEndian.AppendUint32(frame, uint32(len(rec.ID)))
		frame = append(frame, rec.ID...)
		frame = binary.LittleEndian.AppendUint32(frame, uint32(len(rec.Revision)))
		frame = append(frame, rec.Revision...)
		frame = binary.LittleEndian.AppendUint32(frame, uint32(len(rec.Vector)))
		for _, value := range rec.Vector {
			frame = binary.LittleEndian.AppendUint32(frame, math.Float32bits(value))
		}
	}
	binary.LittleEndian.PutUint32(frame[:4], uint32(size))
	binary.LittleEndian.PutUint32(frame[4:8], crc32.ChecksumIEEE(frame[collectionDeltaFrameHead:]))
	return frame
}

func (c *Collection) appendDelta(space collectionSpace, records []VectorRecord, size int64, textEpoch uint64) error {
	dir := collectionSpacePath(c.config.Path, space.Spec.ID)
	g := space.active()
	first := g.ID == 0
	if first {
		last, _, err := collectionDiskIDs(dir)
		if err != nil {
			return err
		}
		if last == math.MaxUint64 {
			return errCollectionIDOverflow
		}
		g = collectionGenerationState{ID: last + 1, Parts: []collectionPartRef{}, SyncedTextEpoch: textEpoch}
	} else if g.SyncedTextEpoch != textEpoch {
		g.SyncedTextEpoch = 0
	}
	if err := c.writer.chill.SyncSnapshot(g.SyncedTextEpoch); err != nil {
		return err
	}
	length, err := appendCollectionDelta(dir, g, encodeCollectionDelta(records, size))
	if err != nil {
		return err
	}
	g.DeltaLength = length
	g.DeltaRecords += len(records)
	return c.commitCollectionSpace(space.Spec.ID, func(current *collectionSpace) {
		if first {
			current.Generations = append(current.Generations, g)
		} else {
			current.Generations[len(current.Generations)-1] = g
		}
	})
}

func appendCollectionDelta(dir string, g collectionGenerationState, frame []byte) (int64, error) {
	path := collectionDeltaPath(dir, g.ID)
	flags := os.O_WRONLY
	if g.DeltaLength == 0 {
		flags |= os.O_CREATE | os.O_TRUNC
	}
	file, err := os.OpenFile(path, flags, 0o600) // #nosec G703
	if errors.Is(err, os.ErrNotExist) && g.DeltaLength > 0 {
		return 0, fmt.Errorf("%w: open vector delta: %w", ErrCollectionCorrupt, err)
	}
	if err != nil {
		return 0, err
	}
	length, err := writeCollectionDelta(file, g.DeltaLength, frame)
	if err = errors.Join(err, file.Close()); err != nil {
		return 0, err
	}
	if g.DeltaLength == 0 {
		err = fsatomic.SyncDir(dir)
	}
	return length, err
}

func writeCollectionDelta(file *os.File, length int64, frame []byte) (int64, error) {
	if length == 0 {
		if _, err := file.WriteString(collectionDeltaHeader); err != nil {
			return 0, err
		}
		length = int64(len(collectionDeltaHeader))
	} else if err := seekCollectionDeltaEnd(file, length); err != nil {
		return 0, err
	}
	if _, err := file.Write(frame); err != nil {
		return 0, err
	}
	return length + int64(len(frame)), file.Sync()
}

func seekCollectionDeltaEnd(file *os.File, length int64) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if err := validateCollectionDeltaFile(info, length); err != nil {
		return err
	}
	if info.Size() > length {
		if err := file.Truncate(length); err != nil {
			return err
		}
		if err := file.Sync(); err != nil {
			return err
		}
	}
	_, err = file.Seek(length, io.SeekStart)
	return err
}

func validateCollectionDeltaFile(info os.FileInfo, length int64) error {
	if !info.Mode().IsRegular() || info.Size() < length {
		return fmt.Errorf("%w: invalid vector delta file or short committed prefix", ErrCollectionCorrupt)
	}
	return nil
}

func readCollectionDelta(ctx context.Context, dir string, dims int,
	g collectionGenerationState) (_ map[Identifier]VectorRecord, retErr error) {
	if err := collectionContextError(ctx); err != nil || g.DeltaLength == 0 {
		return nil, err
	}
	file, err := os.Open(collectionDeltaPath(dir, g.ID)) // #nosec G703
	if err != nil {
		return nil, fmt.Errorf("%w: open vector delta: %w", ErrCollectionCorrupt, err)
	}
	defer func() { retErr = errors.Join(retErr, file.Close()) }()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("%w: stat vector delta: %w", ErrCollectionCorrupt, err)
	}
	if err := validateCollectionDeltaFile(info, g.DeltaLength); err != nil {
		return nil, err
	}
	prefix := &io.LimitedReader{R: file, N: g.DeltaLength}
	var header [len(collectionDeltaHeader)]byte
	if _, err := io.ReadFull(prefix, header[:]); err != nil {
		return nil, fmt.Errorf("%w: read vector delta header: %w", ErrCollectionCorrupt, err)
	}
	if string(header[:]) != collectionDeltaHeader {
		return nil, fmt.Errorf("%w: invalid vector delta header", ErrCollectionCorrupt)
	}
	records := make(map[Identifier]VectorRecord)
	remaining := g.DeltaRecords
	for prefix.N > 0 && remaining > 0 {
		if err := collectionContextError(ctx); err != nil {
			return nil, err
		}
		count, err := readCollectionDeltaFrame(ctx, prefix, dims, records)
		if err != nil {
			return nil, err
		}
		remaining -= count
	}
	if remaining != 0 || prefix.N != 0 {
		return nil, fmt.Errorf("%w: vector delta prefix or record count mismatch", ErrCollectionCorrupt)
	}
	return records, collectionContextError(ctx)
}

func readCollectionDeltaFrame(ctx context.Context, prefix *io.LimitedReader, dims int,
	records map[Identifier]VectorRecord) (int, error) {
	var header [collectionDeltaFrameHead]byte
	if _, err := io.ReadFull(prefix, header[:]); err != nil {
		return 0, fmt.Errorf("%w: read vector delta frame header: %w", ErrCollectionCorrupt, err)
	}
	size := binary.LittleEndian.Uint32(header[:4])
	if size < 4 || size > maxVectorBlobSize || int64(size) > prefix.N {
		return 0, fmt.Errorf("%w: invalid vector delta frame size", ErrCollectionCorrupt)
	}
	payload := make([]byte, size)
	if _, err := io.ReadFull(prefix, payload); err != nil {
		return 0, fmt.Errorf("%w: read vector delta frame: %w", ErrCollectionCorrupt, err)
	}
	if crc32.ChecksumIEEE(payload) != binary.LittleEndian.Uint32(header[4:]) {
		return 0, fmt.Errorf("%w: vector delta checksum mismatch", ErrCollectionCorrupt)
	}
	count := binary.LittleEndian.Uint32(payload[:4])
	data := bytes.NewBuffer(payload[4:])
	if count == 0 || int64(count) > int64(data.Len())/(14+4*int64(dims)) {
		return 0, fmt.Errorf("%w: invalid vector delta frame record count", ErrCollectionCorrupt)
	}
	for range count {
		if err := collectionContextError(ctx); err != nil {
			return 0, err
		}
		rec, err := decodeCollectionDeltaRecord(data, dims)
		if err != nil {
			return 0, err
		}
		records[rec.ID] = rec
	}
	if data.Len() != 0 {
		return 0, fmt.Errorf("%w: extra vector delta frame bytes", ErrCollectionCorrupt)
	}
	return int(count), nil
}

func decodeCollectionDeltaRecord(data *bytes.Buffer, dims int) (VectorRecord, error) {
	id := collectionDeltaString(data)
	revision := collectionDeltaString(data)
	rawDims := data.Next(4)
	if id == "" || revision == "" || len(rawDims) != 4 || binary.LittleEndian.Uint32(rawDims) != uint32(dims) ||
		dims > data.Len()/4 {
		return VectorRecord{}, fmt.Errorf("%w: invalid vector delta record", ErrCollectionCorrupt)
	}
	vector := make([]float32, dims)
	for i := range vector {
		value := math.Float32frombits(binary.LittleEndian.Uint32(data.Next(4)))
		if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
			return VectorRecord{}, fmt.Errorf("%w: non-finite vector delta value", ErrCollectionCorrupt)
		}
		vector[i] = value
	}
	return VectorRecord{ID: Identifier(id), Revision: revision, Vector: vector}, nil
}

func collectionDeltaString(data *bytes.Buffer) string {
	rawSize := data.Next(4)
	if len(rawSize) != 4 {
		return ""
	}
	size := binary.LittleEndian.Uint32(rawSize)
	if uint64(size) > uint64(data.Len()) {
		return ""
	}
	return string(data.Next(int(size)))
}
