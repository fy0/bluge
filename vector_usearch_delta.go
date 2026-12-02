package bluge

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unsafe"

	"github.com/fy0/bluge/index"
	"github.com/fy0/bluge/internal/fsatomic"
)

const (
	usearchDeltaHeader     = "BVDL\x01\x00\x00\x00"
	usearchDeltaFrameHead  = 13
	usearchDeltaSeqSize    = 8
	usearchDeltaCountSize  = 4
	usearchDeltaOpMinSize  = 10
	usearchFieldFilePrefix = "field-"
	usearchFieldFileSuffix = ".usearch"
	usearchGenerationTag   = ".gen-"
	usearchDeltaFilePrefix = "delta-gen-"
	usearchDeltaFileSuffix = ".log"
)

type usearchDeltaKind byte

const (
	deltaRecordCommitted usearchDeltaKind = 1 + iota
	deltaRecordPrepare
	deltaRecordCommit
	deltaRecordAbort
)

const (
	deltaOpUpsert byte = 1 + iota
	deltaOpDelete
)

type usearchDeltaBatch struct {
	seq uint64
	ops []VectorChange
}

type usearchPendingBatch struct {
	usearchDeltaBatch
	startOffset int64
}

type usearchDeltaReplay struct {
	committed   []usearchDeltaBatch
	pending     *usearchPendingBatch
	validOffset int64
	lastSeq     uint64
}

func usearchDeltaPath(root string, generation uint64) string {
	return filepath.Join(root, usearchDeltaFilePrefix+strconv.FormatUint(generation, 10)+usearchDeltaFileSuffix)
}

func usearchGenerationFieldPath(root, field string, generation uint64) string {
	if generation == 0 {
		return usearchFieldPath(root, field)
	}
	return filepath.Join(root, usearchFieldFilePrefix+escapeUsearchField(field)+usearchGenerationTag+
		strconv.FormatUint(generation, 10)+usearchFieldFileSuffix)
}

func usearchDeltaFrameSize(ops []VectorChange) int64 {
	size := int64(usearchDeltaFrameHead + usearchDeltaSeqSize + usearchDeltaCountSize)
	for _, op := range ops {
		size += 1 + 8 + int64(len(op.ID)) + int64(len(op.Field))
		if !op.Delete {
			size += 8 + int64(len(op.Similarity)) + int64(len(op.Vector))*4
		}
		if size > maxVectorBlobSize+usearchDeltaFrameHead {
			break
		}
	}
	return size
}

func encodeUsearchDeltaBatch(kind usearchDeltaKind, seq uint64, ops []VectorChange, frameSize int) []byte {
	frame := make([]byte, usearchDeltaFrameHead, frameSize)
	frame = binary.LittleEndian.AppendUint64(frame, seq)
	frame = binary.LittleEndian.AppendUint32(frame, uint32(len(ops)))
	for _, op := range ops {
		opKind := deltaOpUpsert
		if op.Delete {
			opKind = deltaOpDelete
		}
		frame = append(frame, opKind)
		frame = appendUsearchDeltaString(frame, string(op.ID))
		frame = appendUsearchDeltaString(frame, op.Field)
		if !op.Delete {
			frame = appendUsearchDeltaVector(frame, op)
		}
	}
	sealUsearchDeltaFrame(frame, kind)
	return frame
}

func appendUsearchDeltaString(frame []byte, value string) []byte {
	return append(binary.LittleEndian.AppendUint32(frame, uint32(len(value))), value...)
}

func appendUsearchDeltaVector(frame []byte, op VectorChange) []byte {
	frame = appendUsearchDeltaString(frame, string(op.Similarity))
	frame = binary.LittleEndian.AppendUint32(frame, uint32(len(op.Vector)))
	start := len(frame)
	frame = frame[:start+len(op.Vector)*4]
	for idx, value := range op.Vector {
		binary.LittleEndian.PutUint32(frame[start+idx*4:], math.Float32bits(value))
	}
	return frame
}

func encodeUsearchDeltaMarker(kind usearchDeltaKind, seq uint64) [usearchDeltaFrameHead + usearchDeltaSeqSize]byte {
	var frame [usearchDeltaFrameHead + usearchDeltaSeqSize]byte
	binary.LittleEndian.PutUint64(frame[usearchDeltaFrameHead:], seq)
	sealUsearchDeltaFrame(frame[:], kind)
	return frame
}

func sealUsearchDeltaFrame(frame []byte, kind usearchDeltaKind) {
	payload := frame[usearchDeltaFrameHead:]
	frame[0] = byte(kind)
	binary.LittleEndian.PutUint32(frame[1:5], uint32(len(payload)))
	binary.LittleEndian.PutUint32(frame[5:9], crc32.ChecksumIEEE(frame[:5]))
	binary.LittleEndian.PutUint32(frame[9:13], usearchDeltaChecksum(frame[:1], payload))
}

func usearchDeltaChecksum(kind, payload []byte) uint32 {
	return crc32.Update(crc32.ChecksumIEEE(kind), crc32.IEEETable, payload)
}

type usearchDeltaDecoder struct {
	remaining []byte
	err       error
}

func (d *usearchDeltaDecoder) take(length uint32) []byte {
	if d.err != nil || uint64(length) > uint64(len(d.remaining)) {
		d.err = io.ErrUnexpectedEOF
		return nil
	}
	value := d.remaining[:length]
	d.remaining = d.remaining[length:]
	return value
}

func (d *usearchDeltaDecoder) uint32() uint32 {
	if raw := d.take(4); raw != nil {
		return binary.LittleEndian.Uint32(raw)
	}
	return 0
}

func (d *usearchDeltaDecoder) text() string {
	return string(d.take(d.uint32()))
}

func (d *usearchDeltaDecoder) vector() []float32 {
	dims := d.uint32()
	if dims == 0 || uint64(dims)*4 > uint64(len(d.remaining)) {
		d.err = ErrVectorInvalidDimension
		return nil
	}
	values := d.take(dims * 4)
	vector := make([]float32, dims)
	for idx := range vector {
		vector[idx] = math.Float32frombits(binary.LittleEndian.Uint32(values[idx*4:]))
	}
	return vector
}

func (d *usearchDeltaDecoder) operation() (VectorChange, error) {
	kind := d.take(1)
	if kind == nil {
		return VectorChange{}, d.err
	}
	op := VectorChange{ID: Identifier(d.text()), Field: d.text()}
	switch kind[0] {
	case deltaOpDelete:
		op.Delete = true
	case deltaOpUpsert:
		op.Similarity = VectorSimilarity(d.text())
		op.Vector = d.vector()
	default:
		return VectorChange{}, fmt.Errorf("invalid usearch delta operation kind %d", kind[0])
	}
	if d.err != nil {
		return VectorChange{}, d.err
	}
	if op.ID == "" {
		return VectorChange{}, errors.New("empty usearch delta ID")
	}
	if !op.Delete {
		return op, validateVectorChange(op)
	}
	return op, nil
}

func decodeUsearchDelta(kind usearchDeltaKind, payload []byte) (usearchDeltaBatch, error) {
	if len(payload) < usearchDeltaSeqSize {
		return usearchDeltaBatch{}, errors.New("missing usearch delta sequence")
	}
	batch := usearchDeltaBatch{seq: binary.LittleEndian.Uint64(payload)}
	if batch.seq == 0 {
		return batch, errors.New("invalid zero usearch delta sequence")
	}
	body := payload[usearchDeltaSeqSize:]
	switch kind {
	case deltaRecordCommitted, deltaRecordPrepare:
		ops, err := decodeUsearchDeltaOps(body)
		batch.ops = ops
		return batch, err
	case deltaRecordCommit, deltaRecordAbort:
		if len(body) != 0 {
			return batch, errors.New("invalid usearch delta marker length")
		}
		return batch, nil
	default:
		return batch, fmt.Errorf("invalid usearch delta record kind %d", kind)
	}
}

func decodeUsearchDeltaOps(body []byte) ([]VectorChange, error) {
	decoder := usearchDeltaDecoder{remaining: body}
	count := decoder.uint32()
	if count == 0 || uint64(count) > uint64(len(decoder.remaining)/usearchDeltaOpMinSize) {
		return nil, errors.New("invalid usearch delta operation count")
	}
	ops := make([]VectorChange, 0, min(count, usearchBatchMaxRows))
	for range count {
		op, err := decoder.operation()
		if err != nil {
			return nil, err
		}
		ops = append(ops, op)
	}
	if len(decoder.remaining) != 0 {
		return nil, errors.New("trailing bytes in usearch delta record")
	}
	return ops, nil
}

func readUsearchDelta(reader io.Reader, size int64, minSeq uint64) (usearchDeltaReplay, error) {
	result := usearchDeltaReplay{lastSeq: minSeq}
	var header [len(usearchDeltaHeader)]byte
	if size < int64(len(header)) {
		return result, nil
	}
	if _, err := io.ReadFull(reader, header[:]); err != nil {
		if isUsearchDeltaTail(err) {
			return result, nil
		}
		return result, err
	}
	if string(header[:]) != usearchDeltaHeader {
		return result, errors.New("invalid usearch delta magic or version")
	}
	result.validOffset = int64(len(header))
	for size-result.validOffset >= usearchDeltaFrameHead {
		kind, batch, frameSize, err := readUsearchDeltaFrame(reader, size-result.validOffset)
		if err == nil && batch.seq > minSeq {
			err = result.replayRecord(kind, batch)
		}
		if err != nil {
			if err == errUsearchDeltaTail {
				break
			}
			return result, fmt.Errorf("usearch delta at offset %d: %w", result.validOffset, err)
		}
		result.validOffset += frameSize
	}
	return result, nil
}

var errUsearchDeltaTail = errors.New("torn usearch delta frame")

func isUsearchDeltaTail(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

func readUsearchDeltaFrame(reader io.Reader, remaining int64) (usearchDeltaKind, usearchDeltaBatch, int64, error) {
	var header [usearchDeltaFrameHead]byte
	if _, err := io.ReadFull(reader, header[:]); err != nil {
		if isUsearchDeltaTail(err) {
			err = errUsearchDeltaTail
		}
		return 0, usearchDeltaBatch{}, 0, err
	}
	if binary.LittleEndian.Uint32(header[5:9]) != crc32.ChecksumIEEE(header[:5]) {
		return 0, usearchDeltaBatch{}, 0, errors.New("usearch delta header CRC32 mismatch")
	}
	length := binary.LittleEndian.Uint32(header[1:5])
	if length > maxVectorBlobSize {
		return 0, usearchDeltaBatch{}, 0, fmt.Errorf("oversized usearch delta payload: %d bytes", length)
	}
	frameSize := usearchDeltaFrameHead + int64(length)
	if frameSize > remaining {
		return 0, usearchDeltaBatch{}, 0, errUsearchDeltaTail
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(reader, payload); err != nil {
		if isUsearchDeltaTail(err) {
			err = errUsearchDeltaTail
		}
		return 0, usearchDeltaBatch{}, 0, err
	}
	if binary.LittleEndian.Uint32(header[9:13]) != usearchDeltaChecksum(header[:1], payload) {
		return 0, usearchDeltaBatch{}, 0, errors.New("usearch delta CRC32 mismatch")
	}
	kind := usearchDeltaKind(header[0])
	batch, err := decodeUsearchDelta(kind, payload)
	return kind, batch, frameSize, err
}

func (r *usearchDeltaReplay) replayRecord(kind usearchDeltaKind, batch usearchDeltaBatch) error {
	switch kind {
	case deltaRecordCommitted:
		if r.pending != nil || batch.seq <= r.lastSeq {
			return fmt.Errorf("unexpected usearch delta batch sequence %d", batch.seq)
		}
		r.committed = append(r.committed, batch)
		r.lastSeq = batch.seq
	case deltaRecordPrepare:
		if r.pending != nil {
			if r.pending.seq != batch.seq {
				return fmt.Errorf("unexpected usearch delta batch sequence %d", batch.seq)
			}
			r.pending.ops = append(r.pending.ops, batch.ops...)
			return nil
		}
		if batch.seq <= r.lastSeq {
			return fmt.Errorf("unexpected usearch delta batch sequence %d", batch.seq)
		}
		r.pending = &usearchPendingBatch{usearchDeltaBatch: batch, startOffset: r.validOffset}
	case deltaRecordCommit, deltaRecordAbort:
		if r.pending == nil || r.pending.seq != batch.seq {
			return fmt.Errorf("unmatched usearch delta marker sequence %d", batch.seq)
		}
		if kind == deltaRecordCommit {
			r.committed = append(r.committed, r.pending.usearchDeltaBatch)
			r.lastSeq = batch.seq
		}
		r.pending = nil
	}
	return nil
}

func replayUsearchDelta(path string, minSeq uint64, readOnly bool) (usearchDeltaReplay, error) {
	flags := os.O_RDONLY
	if !readOnly {
		flags = os.O_RDWR
	}
	file, err := os.OpenFile(path, flags, 0)
	if errors.Is(err, os.ErrNotExist) {
		return usearchDeltaReplay{lastSeq: minSeq}, nil
	}
	if err != nil {
		return usearchDeltaReplay{}, err
	}
	info, err := file.Stat()
	if err != nil {
		return usearchDeltaReplay{}, errors.Join(err, file.Close())
	}
	result, err := readUsearchDelta(file, info.Size(), minSeq)
	if err == nil && !readOnly && result.validOffset > 0 && result.validOffset < info.Size() {
		err = truncateUsearchDelta(file, result.validOffset)
	}
	if err := errors.Join(err, file.Close()); err != nil {
		return result, err
	}
	if !readOnly && result.validOffset == 0 {
		return result, removeUsearchFiles(filepath.Dir(path), []string{path})
	}
	return result, nil
}

func truncateUsearchDelta(file *os.File, offset int64) error {
	if err := file.Truncate(offset); err != nil {
		return err
	}
	return file.Sync()
}

func openUSearchVectorIndexReadOnly(api usearchNativeAPI, root string, options USearchVectorOptions) (*usearchVectorIndex, error) {
	for range 4 {
		manifest, before, err := readUsearchManifestWithStat(root)
		if err != nil {
			return nil, err
		}
		u, loadErr := loadUSearchVectorIndex(api, root, options, manifest, true)
		if sameUsearchManifestFile(root, before) {
			return u, loadErr
		}
		if u != nil {
			_ = u.Close()
		}
	}
	return nil, errors.New("usearch checkpoint generation kept changing during read-only open")
}

func readUsearchManifestWithStat(root string) (usearchManifest, os.FileInfo, error) {
	file, err := os.Open(usearchManifestPath(root))
	if errors.Is(err, os.ErrNotExist) {
		return newUsearchManifest(), nil, nil
	}
	if err != nil {
		return usearchManifest{}, nil, err
	}
	info, statErr := file.Stat()
	var data []byte
	var readErr error
	if statErr == nil {
		data, readErr = io.ReadAll(file)
	}
	if err := errors.Join(statErr, readErr, file.Close()); err != nil {
		return usearchManifest{}, nil, err
	}
	manifest, err := decodeUsearchManifest(data)
	return manifest, info, err
}

func sameUsearchManifestFile(root string, before os.FileInfo) bool {
	after, err := os.Stat(usearchManifestPath(root))
	if before == nil {
		return errors.Is(err, os.ErrNotExist)
	}
	return err == nil && os.SameFile(before, after)
}

func loadUSearchVectorIndex(api usearchNativeAPI, root string, options USearchVectorOptions,
	manifest usearchManifest, readOnly bool) (*usearchVectorIndex, error) {
	if manifest.NextKey == 0 || manifest.IDs == nil || manifest.Fields == nil {
		return nil, errors.New("invalid usearch manifest")
	}
	u := &usearchVectorIndex{
		api:                 api,
		root:                root,
		options:             options,
		manifest:            manifest,
		reverse:             make(map[uint64]Identifier, len(manifest.IDs)),
		indices:             make(map[string]unsafe.Pointer, len(manifest.Fields)),
		deltaEnabled:        true,
		readOnly:            readOnly,
		removedSinceCompact: make(map[string]int),
	}
	if err := u.loadFields(); err != nil {
		return nil, errors.Join(err, u.Close())
	}
	if err := u.replayDelta(); err != nil {
		return nil, errors.Join(err, u.Close())
	}
	return u, nil
}

func (u *usearchVectorIndex) replayDelta() error {
	replay, err := replayUsearchDelta(usearchDeltaPath(u.root, u.manifest.Generation), u.manifest.DeltaSeq, u.readOnly)
	if err != nil {
		return err
	}
	for _, batch := range replay.committed {
		if _, err := mergeVectorFieldSpecs(batch.ops, u.manifest.Fields); err != nil {
			return fmt.Errorf("usearch delta sequence %d: %w", batch.seq, err)
		}
		if err := u.applyDeltaInMemory(batch.ops); err != nil {
			return err
		}
		u.deltaOps += len(batch.ops)
	}
	if replay.pending != nil {
		if _, err := mergeVectorFieldSpecs(replay.pending.ops, u.manifest.Fields); err != nil {
			return fmt.Errorf("usearch pending delta sequence %d: %w", replay.pending.seq, err)
		}
		if !u.readOnly {
			u.pendingRecovery = replay.pending
		}
	}
	u.deltaSeq = replay.lastSeq
	u.deltaBytes = replay.validOffset
	return nil
}

type usearchDocumentChanges struct {
	deleteAll bool
	fields    map[string]VectorChange
}

func normalizeVectorChanges(changes []VectorChange, knownIDs map[string]uint64) []VectorChange {
	byID := make(map[Identifier]*usearchDocumentChanges)
	var order []Identifier
	for _, change := range changes {
		_, known := knownIDs[string(change.ID)]
		doc := byID[change.ID]
		if doc == nil {
			if change.Delete && !known {
				continue
			}
			doc = &usearchDocumentChanges{fields: make(map[string]VectorChange)}
			byID[change.ID] = doc
			order = append(order, change.ID)
		}
		doc.merge(change, known)
	}
	var effective []VectorChange
	for _, id := range order {
		doc := byID[id]
		if doc.deleteAll {
			effective = append(effective, VectorChange{ID: id, Delete: true})
		}
		for _, field := range sortedMapKeys(doc.fields) {
			effective = append(effective, doc.fields[field])
		}
	}
	return effective
}

func (d *usearchDocumentChanges) merge(change VectorChange, known bool) {
	switch {
	case change.Delete && change.Field == "":
		clear(d.fields)
		d.deleteAll = known
	case change.Delete && (!known || d.deleteAll):
		delete(d.fields, change.Field)
	default:
		d.fields[change.Field] = change
	}
}

func (u *usearchVectorIndex) applyDeltaInMemory(ops []VectorChange) error {
	batches := u.coalesceChanges(ops)
	for _, field := range sortedMapKeys(batches) {
		if err := u.applyFieldChanges(field, batches[field]); err != nil {
			return err
		}
	}
	for id := range usearchNetDeleteIDs(ops) {
		delete(u.reverse, u.manifest.IDs[id])
		delete(u.manifest.IDs, id)
	}
	return nil
}

func (u *usearchVectorIndex) applyDeltaChanges(changes []VectorChange, commit func() error) error {
	if _, err := mergeVectorFieldSpecs(changes, u.manifest.Fields); err != nil {
		return err
	}
	ops := normalizeVectorChanges(changes, u.manifest.IDs)
	if len(ops) == 0 {
		if commit != nil {
			return commit()
		}
		return nil
	}
	seq := u.deltaSeq + 1
	if commit != nil {
		return u.applyPreparedDelta(ops, seq, commit)
	}
	size := usearchDeltaFrameSize(ops)
	if size > maxVectorBlobSize+usearchDeltaFrameHead || size >= u.options.CheckpointMaxDeltaBytes ||
		len(ops) >= u.options.CheckpointMaxDeltaOps {
		return u.applyCheckpointBatch(ops, seq)
	}
	return u.applyCommittedDelta(ops, seq, int(size))
}

func (u *usearchVectorIndex) applyCheckpointBatch(ops []VectorChange, seq uint64) error {
	if err := u.applyDeltaInMemory(ops); err != nil {
		return u.breakDelta(err)
	}
	u.deltaSeq = seq
	if err := u.checkpointLocked(false); err != nil {
		return u.breakDelta(err)
	}
	return nil
}

func (u *usearchVectorIndex) applyCommittedDelta(ops []VectorChange, seq uint64, size int) error {
	if err := u.applyDeltaInMemory(ops); err != nil {
		return u.breakDelta(err)
	}
	if err := u.appendDelta(encodeUsearchDeltaBatch(deltaRecordCommitted, seq, ops, size)); err != nil {
		return u.breakDelta(err)
	}
	return u.finishDeltaBatch(seq, len(ops))
}

func (u *usearchVectorIndex) applyPreparedDelta(ops []VectorChange, seq uint64, commit func() error) error {
	prevOffset := max(u.deltaBytes, int64(len(usearchDeltaHeader)))
	if err := u.appendPreparedFrames(seq, ops); err != nil {
		return u.breakDelta(err)
	}
	if err := commit(); err != nil {
		if errors.Is(err, index.ErrBatchPersistUncertain) {
			return u.breakDelta(err)
		}
		if rollbackErr := u.rollbackDelta(seq, prevOffset); rollbackErr != nil {
			return u.breakDelta(errors.Join(err, rollbackErr))
		}
		return err
	}
	if err := u.applyDeltaInMemory(ops); err != nil {
		return u.breakDelta(err)
	}
	if err := u.appendDeltaMarker(deltaRecordCommit, seq); err != nil {
		return u.breakDelta(err)
	}
	return u.finishDeltaBatch(seq, len(ops))
}

func (u *usearchVectorIndex) appendPreparedFrames(seq uint64, ops []VectorChange) error {
	const maxFrame = maxVectorBlobSize + usearchDeltaFrameHead
	const overhead = int64(usearchDeltaFrameHead + usearchDeltaSeqSize + usearchDeltaCountSize)
	start := 0
	for start < len(ops) {
		end, size := start, overhead
		for end < len(ops) {
			opSize := usearchDeltaOpSize(ops[end])
			if overhead+opSize > maxFrame {
				return fmt.Errorf("usearch delta operation exceeds %d byte frame limit", maxVectorBlobSize)
			}
			if end > start && size+opSize > maxFrame {
				break
			}
			size += opSize
			end++
		}
		if err := u.appendDelta(encodeUsearchDeltaBatch(deltaRecordPrepare, seq, ops[start:end], int(size))); err != nil {
			return err
		}
		start = end
	}
	return nil
}

func usearchDeltaOpSize(op VectorChange) int64 {
	size := int64(1 + 8 + len(op.ID) + len(op.Field))
	if !op.Delete {
		size += 8 + int64(len(op.Similarity)) + int64(len(op.Vector))*4
	}
	return size
}

func (u *usearchVectorIndex) finishDeltaBatch(seq uint64, count int) error {
	u.deltaSeq = seq
	u.deltaOps += count
	if u.deltaOps >= u.options.CheckpointMaxDeltaOps || u.deltaBytes >= u.options.CheckpointMaxDeltaBytes {
		return u.checkpointLocked(false)
	}
	return nil
}

func (u *usearchVectorIndex) breakDelta(err error) error {
	u.brokenErr = err
	return err
}

func (u *usearchVectorIndex) openDelta() error {
	if u.deltaFile != nil {
		return nil
	}
	file, err := os.OpenFile(usearchDeltaPath(u.root, u.manifest.Generation), os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	if u.deltaBytes == 0 {
		if _, err := file.WriteString(usearchDeltaHeader); err != nil {
			return errors.Join(err, file.Close())
		}
	} else if _, err := file.Seek(u.deltaBytes, io.SeekStart); err != nil {
		return errors.Join(err, file.Close())
	}
	u.deltaFile = file
	return nil
}

func (u *usearchVectorIndex) appendDelta(frame []byte) error {
	if err := u.openDelta(); err != nil {
		return err
	}
	if _, err := u.deltaFile.Write(frame); err != nil {
		return err
	}
	if err := u.deltaFile.Sync(); err != nil {
		return err
	}
	if u.deltaBytes == 0 {
		if err := fsatomic.SyncDir(u.root); err != nil {
			return err
		}
		u.deltaBytes = int64(len(usearchDeltaHeader))
	}
	u.deltaBytes += int64(len(frame))
	return nil
}

func (u *usearchVectorIndex) appendDeltaMarker(kind usearchDeltaKind, seq uint64) error {
	frame := encodeUsearchDeltaMarker(kind, seq)
	return u.appendDelta(frame[:])
}

func (u *usearchVectorIndex) rollbackDelta(seq uint64, offset int64) error {
	if err := u.openDelta(); err != nil {
		return err
	}
	if err := u.deltaFile.Truncate(offset); err != nil {
		if _, seekErr := u.deltaFile.Seek(u.deltaBytes, io.SeekStart); seekErr != nil {
			return errors.Join(err, seekErr)
		}
		if abortErr := u.appendDeltaMarker(deltaRecordAbort, seq); abortErr != nil {
			return errors.Join(err, abortErr)
		}
		return nil
	}
	u.deltaBytes = offset
	_, seekErr := u.deltaFile.Seek(offset, io.SeekStart)
	return errors.Join(seekErr, u.deltaFile.Sync())
}

func (u *usearchVectorIndex) closeDelta() error {
	if u.deltaFile == nil {
		return nil
	}
	err := u.deltaFile.Close()
	u.deltaFile = nil
	return err
}

func (u *usearchVectorIndex) Checkpoint() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if err := u.checkWritableLocked(); err != nil {
		return err
	}
	if !u.deltaEnabled {
		return nil
	}
	return u.checkpointLocked(true)
}

func (u *usearchVectorIndex) checkpointLocked(forceCompact bool) error {
	next := u.manifest
	next.Generation++
	next.DeltaSeq = u.deltaSeq
	paths, err := u.saveCheckpointFields(next.Generation, forceCompact)
	if err != nil {
		return errors.Join(err, removeUsearchFiles(u.root, paths))
	}
	if err := writeUsearchManifest(u.root, next); err != nil {
		return u.breakDelta(err)
	}
	u.manifest = next
	_ = u.closeDelta()
	u.deltaOps, u.deltaBytes = 0, 0
	_ = cleanupUsearchGenerations(u.root, next.Generation)
	return nil
}

func (u *usearchVectorIndex) saveCheckpointFields(generation uint64, forceCompact bool) ([]string, error) {
	paths := make([]string, 0, len(u.indices))
	for _, field := range sortedMapKeys(u.indices) {
		handle := u.indices[field]
		if err := u.compactCheckpointField(field, handle, forceCompact); err != nil {
			return paths, err
		}
		path := usearchGenerationFieldPath(u.root, field, generation)
		paths = append(paths, path)
		if err := u.persistFieldAt(path, handle, fsatomic.Publish); err != nil {
			return paths, fmt.Errorf("checkpoint usearch field %q: %w", field, err)
		}
	}
	return paths, nil
}

func (u *usearchVectorIndex) compactCheckpointField(field string, handle unsafe.Pointer, force bool) error {
	removed := u.removedSinceCompact[field]
	if removed == 0 || (!force && float64(removed) < max(1, float64(u.api.size(handle))*u.options.CompactRemovalRatio)) {
		return nil
	}
	if err := u.nativeStatus(handle, u.api.compact(handle), usearchCompactAction); err != nil {
		return u.breakDelta(fmt.Errorf("compact usearch field %q: %w", field, err))
	}
	delete(u.removedSinceCompact, field)
	return nil
}

func writeUsearchCheckpointManifest(root string, manifest usearchManifest) error {
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(root, usearchTempPattern)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Sync(), file.Close()); err != nil {
		return err
	}
	return fsatomic.Replace(file.Name(), usearchManifestPath(root))
}

func cleanupUsearchGenerations(root string, keep uint64) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	var paths []string
	for _, entry := range entries {
		if !entry.IsDir() && staleUsearchFile(entry.Name(), keep) {
			paths = append(paths, filepath.Join(root, entry.Name()))
		}
	}
	return removeUsearchFiles(root, paths)
}

func staleUsearchFile(name string, keep uint64) bool {
	if strings.HasPrefix(name, strings.TrimSuffix(usearchTempPattern, "*")) {
		return true
	}
	var generation string
	switch {
	case strings.HasPrefix(name, usearchDeltaFilePrefix) && strings.HasSuffix(name, usearchDeltaFileSuffix):
		generation = strings.TrimSuffix(strings.TrimPrefix(name, usearchDeltaFilePrefix), usearchDeltaFileSuffix)
	case strings.HasPrefix(name, usearchFieldFilePrefix) && strings.HasSuffix(name, usearchFieldFileSuffix):
		field := strings.TrimSuffix(name, usearchFieldFileSuffix)
		_, suffix, found := strings.Cut(field, usearchGenerationTag)
		if !found {
			return keep != 0
		}
		generation = suffix
	default:
		return false
	}
	parsed, err := strconv.ParseUint(generation, 10, 64)
	return err == nil && parsed != keep
}

func removeUsearchFiles(root string, paths []string) error {
	var result error
	var removed bool
	for _, path := range paths {
		if err := os.Remove(path); err == nil {
			removed = true
		} else if !errors.Is(err, os.ErrNotExist) {
			result = errors.Join(result, err)
		}
	}
	if removed {
		result = errors.Join(result, fsatomic.SyncDir(root))
	}
	return result
}

func usearchNetDeleteIDs(ops []VectorChange) map[string]struct{} {
	var deleted map[string]struct{}
	for _, op := range ops {
		if op.Delete && op.Field == "" {
			if deleted == nil {
				deleted = make(map[string]struct{})
			}
			deleted[string(op.ID)] = struct{}{}
		} else if !op.Delete {
			delete(deleted, string(op.ID))
		}
	}
	return deleted
}

func (u *usearchVectorIndex) reconcilePending(snapshot *index.Snapshot) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	pending := u.pendingRecovery
	if pending == nil {
		return nil
	}
	committed, err := u.probePending(snapshot, pending.ops)
	if err != nil {
		return fmt.Errorf("usearch pending sequence %d: %w", pending.seq, err)
	}
	if committed {
		if err := u.rollForwardDelta(pending.usearchDeltaBatch); err != nil {
			return u.breakDelta(err)
		}
	} else if err := u.rollbackDelta(pending.seq, pending.startOffset); err != nil {
		return u.breakDelta(err)
	}
	u.pendingRecovery = nil
	return nil
}

func (u *usearchVectorIndex) rollForwardDelta(batch usearchDeltaBatch) error {
	if err := u.applyDeltaInMemory(batch.ops); err != nil {
		return err
	}
	if err := u.appendDeltaMarker(deltaRecordCommit, batch.seq); err != nil {
		return err
	}
	u.deltaSeq = batch.seq
	u.deltaOps += len(batch.ops)
	return nil
}

func (u *usearchVectorIndex) probePending(snapshot *index.Snapshot, ops []VectorChange) (bool, error) {
	probes := make(map[string]bool)
	for id := range usearchNetDeleteIDs(ops) {
		if _, known := u.manifest.IDs[id]; known {
			probes[id] = false
		}
	}
	for _, op := range ops {
		if _, known := u.manifest.IDs[string(op.ID)]; !op.Delete && !known {
			probes[string(op.ID)] = true
		}
	}
	if len(probes) == 0 {
		return false, fmt.Errorf("%w: no ID insertion or deletion to verify", ErrVectorDrift)
	}
	found, err := snapshot.DocNumbersByIDs(sortedMapKeys(probes))
	if err != nil {
		return false, err
	}
	matches := 0
	for id, wantPresent := range probes {
		if _, present := found[id]; present == wantPresent {
			matches++
		}
	}
	if matches != 0 && matches != len(probes) {
		return false, fmt.Errorf("%w: text IDs only partially match the pending batch", ErrVectorDrift)
	}
	return matches == len(probes), nil
}
