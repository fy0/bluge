package bluge

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"slices"
	"strings"

	"github.com/blevesearch/mmap-go"
)

const (
	collectionMetaMagic    = "BCMT\x01\x00\x00\x00"
	collectionMetaHeader   = 64
	collectionMetaKeySize  = 16
	collectionMetaSlotSize = 4
)

var errCollectionMetaBlobTooLarge = errors.New("collection part string blob is too large")

type collectionMetaEntry struct {
	ID       Identifier
	Revision string
}

type collectionPartMeta struct {
	mm                  mmap.MMap
	file                *os.File
	count, sorted, blob int
}

type collectionMetaLayout struct {
	slots             []uint32
	revisionSlots     []uint32
	revisionOffsets   []uint32
	idsSize, blobSize uint64
}

func layoutCollectionMeta(entries []collectionMetaEntry) (collectionMetaLayout, error) {
	var layout collectionMetaLayout
	if len(entries) == 0 || uint64(len(entries)) > math.MaxUint32 {
		return layout, errors.New("invalid collection part metadata count")
	}
	layout.slots = make([]uint32, len(entries))
	layout.revisionSlots = make([]uint32, len(entries))
	layout.revisionOffsets = make([]uint32, len(entries))
	for slot, entry := range entries {
		if entry.ID == "" || entry.Revision == "" {
			return layout, errors.New("empty collection part ID or revision")
		}
		layout.idsSize += uint64(len(entry.ID))
		if layout.idsSize > math.MaxUint32 {
			return layout, errCollectionMetaBlobTooLarge
		}
		layout.slots[slot], layout.revisionSlots[slot] = uint32(slot), uint32(slot)
	}
	slices.SortFunc(layout.slots, func(left, right uint32) int {
		return strings.Compare(string(entries[left].ID), string(entries[right].ID))
	})
	for pos := 1; pos < len(layout.slots); pos++ {
		if entries[layout.slots[pos-1]].ID == entries[layout.slots[pos]].ID {
			return layout, errors.New("duplicate collection part ID")
		}
	}
	err := layout.layoutRevisions(entries)
	return layout, err
}

func (layout *collectionMetaLayout) layoutRevisions(entries []collectionMetaEntry) error {
	slices.SortFunc(layout.revisionSlots, func(left, right uint32) int {
		return strings.Compare(entries[left].Revision, entries[right].Revision)
	})
	layout.blobSize = layout.idsSize
	var previous string
	var offset uint32
	for _, slot := range layout.revisionSlots {
		revision := entries[slot].Revision
		if revision != previous {
			offset = uint32(layout.blobSize)
			layout.blobSize += uint64(len(revision))
			if layout.blobSize > math.MaxUint32 {
				return errCollectionMetaBlobTooLarge
			}
			previous = revision
		}
		layout.revisionOffsets[slot] = offset
	}
	return nil
}

func writeCollectionPartMeta(path string, entries []collectionMetaEntry) (int64, error) {
	layout, err := layoutCollectionMeta(entries)
	if err != nil {
		return 0, err
	}
	var header [collectionMetaHeader]byte
	copy(header[:], collectionMetaMagic)
	count := uint64(len(entries))
	sorted := collectionMetaHeader + collectionMetaKeySize*count
	blob := sorted + collectionMetaSlotSize*count
	binary.LittleEndian.PutUint32(header[8:], uint32(count))
	binary.LittleEndian.PutUint64(header[16:], collectionMetaHeader)
	binary.LittleEndian.PutUint64(header[24:], sorted)
	binary.LittleEndian.PutUint64(header[32:], blob)
	binary.LittleEndian.PutUint64(header[40:], layout.blobSize)
	size := int64(blob + layout.blobSize)
	err = writeCollectionChecksummedFile(path, header[:], 48, func(w *bufio.Writer) error {
		return writeCollectionMetaBody(w, entries, layout)
	})
	if err != nil {
		return 0, err
	}
	return size, nil
}

func writeCollectionMetaBody(w *bufio.Writer, entries []collectionMetaEntry, layout collectionMetaLayout) error {
	var row [collectionMetaKeySize]byte
	var idOffset uint32
	for slot, entry := range entries {
		binary.LittleEndian.PutUint32(row[:], idOffset)
		binary.LittleEndian.PutUint32(row[4:], uint32(len(entry.ID)))
		binary.LittleEndian.PutUint32(row[8:], layout.revisionOffsets[slot])
		binary.LittleEndian.PutUint32(row[12:], uint32(len(entry.Revision)))
		if _, err := w.Write(row[:]); err != nil {
			return err
		}
		idOffset += uint32(len(entry.ID))
	}
	for _, slot := range layout.slots {
		binary.LittleEndian.PutUint32(row[:], slot)
		if _, err := w.Write(row[:collectionMetaSlotSize]); err != nil {
			return err
		}
	}
	for _, entry := range entries {
		if _, err := w.WriteString(string(entry.ID)); err != nil {
			return err
		}
	}
	offset := uint32(layout.idsSize)
	for _, slot := range layout.revisionSlots {
		if layout.revisionOffsets[slot] == offset {
			revision := entries[slot].Revision
			if _, err := w.WriteString(revision); err != nil {
				return err
			}
			offset += uint32(len(revision))
		}
	}
	return nil
}

func writeCollectionChecksummedFile(path string, header []byte, crcOffset int, writeBody func(*bufio.Writer) error) (retErr error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G703
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, file.Close()) }()
	if _, err := file.Write(header); err != nil {
		return err
	}
	checksum := crc32.NewIEEE()
	w := bufio.NewWriter(io.MultiWriter(file, checksum))
	if err := writeBody(w); err != nil {
		return err
	}
	if err := w.Flush(); err != nil {
		return err
	}
	binary.LittleEndian.PutUint32(header[crcOffset:], checksum.Sum32())
	if _, err := file.WriteAt(header[crcOffset:crcOffset+4], int64(crcOffset)); err != nil {
		return err
	}
	return file.Sync()
}

func mapCollectionPartFile(path string, size, minimum int64) (mmap.MMap, *os.File, error) {
	file, err := os.Open(path) // #nosec G703
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %w", ErrCollectionCorrupt, err)
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != size || size < minimum || size > int64(math.MaxInt) {
		return nil, nil, errors.Join(fmt.Errorf("%w: invalid part file %s: %v", ErrCollectionCorrupt, path, err), file.Close())
	}
	mm, err := mmap.Map(file, mmap.RDONLY, 0)
	if err != nil {
		return nil, nil, errors.Join(fmt.Errorf("%w: %w", ErrCollectionCorrupt, err), file.Close())
	}
	return mm, file, nil
}

func openCollectionPartMeta(path string, expectedCount uint32, expectedSize int64) (*collectionPartMeta, error) {
	mm, file, err := mapCollectionPartFile(path, expectedSize, collectionMetaHeader)
	if err != nil {
		return nil, err
	}
	m := &collectionPartMeta{mm: mm, file: file}
	if !m.readHeader(expectedCount) {
		return nil, errors.Join(fmt.Errorf("%w: invalid part metadata header", ErrCollectionCorrupt), m.Close())
	}
	return m, nil
}

func (m *collectionPartMeta) readHeader(count uint32) bool {
	data := m.mm[:collectionMetaHeader]
	sorted := collectionMetaHeader + collectionMetaKeySize*uint64(count)
	blob := sorted + collectionMetaSlotSize*uint64(count)
	length := binary.LittleEndian.Uint64(data[40:])
	if string(data[:8]) != collectionMetaMagic || count == 0 || binary.LittleEndian.Uint32(data[8:]) != count ||
		binary.LittleEndian.Uint32(data[12:]) != 0 || binary.LittleEndian.Uint64(data[16:]) != collectionMetaHeader ||
		binary.LittleEndian.Uint64(data[24:]) != sorted || binary.LittleEndian.Uint64(data[32:]) != blob ||
		length > math.MaxUint32 || blob+length != uint64(len(m.mm)) ||
		binary.LittleEndian.Uint32(data[52:]) != 0 || binary.LittleEndian.Uint64(data[56:]) != 0 {
		return false
	}
	m.count, m.sorted, m.blob = int(count), int(sorted), int(blob)
	return true
}

func (m *collectionPartMeta) Verify() error {
	if crc32.ChecksumIEEE(m.mm[collectionMetaHeader:]) != binary.LittleEndian.Uint32(m.mm[48:]) {
		return fmt.Errorf("%w: part metadata checksum mismatch", ErrCollectionCorrupt)
	}
	for pos := range m.count {
		if _, ok := m.RevBytes(uint64(pos) + 1); !ok {
			return fmt.Errorf("%w: invalid part metadata revision row", ErrCollectionCorrupt)
		}
	}
	var previous []byte
	for pos := range m.count {
		id, ok := m.IDBytes(m.sortedKey(pos))
		if !ok || bytes.Compare(previous, id) >= 0 {
			return fmt.Errorf("%w: invalid part metadata ID ordering", ErrCollectionCorrupt)
		}
		previous = id
	}
	return nil
}

func verifyCollectionPartMeta(path string, expectedCount uint32, expectedSize int64) error {
	m, err := openCollectionPartMeta(path, expectedCount, expectedSize)
	if err != nil {
		return err
	}
	return errors.Join(m.Verify(), m.Close())
}

func (m *collectionPartMeta) Count() int { return m.count }

func (m *collectionPartMeta) IDBytes(key uint64) ([]byte, bool) { return m.fieldBytes(key, 0) }

func (m *collectionPartMeta) RevBytes(key uint64) ([]byte, bool) { return m.fieldBytes(key, 8) }

func (m *collectionPartMeta) fieldBytes(key uint64, field int) ([]byte, bool) {
	if key == 0 || key > uint64(m.count) {
		return nil, false
	}
	row := m.mm[collectionMetaHeader+int(key-1)*collectionMetaKeySize+field:]
	start := uint64(m.blob) + uint64(binary.LittleEndian.Uint32(row))
	length := uint64(binary.LittleEndian.Uint32(row[4:]))
	if length == 0 || start+length > uint64(len(m.mm)) {
		return nil, false
	}
	return m.mm[start : start+length : start+length], true
}

func (m *collectionPartMeta) sortedKey(pos int) uint64 {
	return uint64(binary.LittleEndian.Uint32(m.mm[m.sorted+pos*collectionMetaSlotSize:])) + 1
}

func (m *collectionPartMeta) Lookup(id []byte) (uint64, []byte, bool) {
	low, high := 0, m.count
	for low < high {
		mid := low + (high-low)/2
		key := m.sortedKey(mid)
		stored, ok := m.IDBytes(key)
		if !ok {
			return 0, nil, false
		}
		switch order := bytes.Compare(stored, id); {
		case order < 0:
			low = mid + 1
		case order > 0:
			high = mid
		default:
			rev, ok := m.RevBytes(key)
			if ok {
				return key, rev, true
			}
			return 0, nil, false
		}
	}
	return 0, nil, false
}

func (m *collectionPartMeta) Close() error {
	if m == nil || m.file == nil {
		return nil
	}
	err := m.mm.Unmap()
	err = errors.Join(err, m.file.Close())
	m.mm, m.file, m.count = nil, nil, 0
	return err
}
