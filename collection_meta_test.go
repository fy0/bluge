package bluge

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"os"
	"path/filepath"
	"testing"
)

func TestCollectionPartMetaRoundTrip(t *testing.T) {
	path := collectionPartMetaPath(t.TempDir(), 1)
	entries := []collectionMetaEntry{{ID: "z", Revision: "shared"}, {ID: "a", Revision: "other"}, {ID: "m", Revision: "shared"}}
	size, err := writeCollectionPartMeta(path, entries)
	deltaCheck(t, err)
	wantSize := int64(collectionMetaHeader + 20*len(entries) + len("zamsharedother"))
	if size != wantSize {
		t.Fatalf("size = %d, want %d (deduplicated)", size, wantSize)
	}
	m, err := openCollectionPartMeta(path, uint32(len(entries)), size)
	deltaCheck(t, err)
	t.Cleanup(func() { deltaCheck(t, m.Close()) })
	deltaCheck(t, m.Verify())
	if m.Count() != len(entries) {
		t.Fatalf("count = %d", m.Count())
	}
	for slot, entry := range entries {
		wantKey := uint64(slot) + 1
		id, idOK := m.IDBytes(wantKey)
		rev, revOK := m.RevBytes(wantKey)
		key, lookupRev, ok := m.Lookup([]byte(entry.ID))
		if !idOK || !revOK || !ok || key != wantKey || Identifier(id) != entry.ID ||
			string(rev) != entry.Revision || !bytes.Equal(lookupRev, rev) {
			t.Fatalf("slot %d: got %q/%q, lookup (%d, %q, %v)", slot, id, rev, key, lookupRev, ok)
		}
	}
	for _, key := range []uint64{0, 4, ^uint64(0)} {
		if _, ok := m.IDBytes(key); ok {
			t.Fatalf("accepted invalid key %d", key)
		}
		if _, ok := m.RevBytes(key); ok {
			t.Fatalf("accepted invalid key %d", key)
		}
	}
	if _, _, ok := m.Lookup([]byte("absent")); ok {
		t.Fatal("lookup found absent ID")
	}
	id := []byte("m")
	if allocs := testing.AllocsPerRun(100, func() {
		if key, rev, ok := m.Lookup(id); key != 3 || string(rev) != "shared" || !ok {
			t.Fatal("lookup failed")
		}
	}); allocs != 0 {
		t.Fatalf("lookup allocated %g times per call", allocs)
	}
	deltaCheck(t, m.Close())
	deltaCheck(t, (*collectionPartMeta)(nil).Close())
	deltaCheck(t, os.Remove(path)) // #nosec G703
}

func TestCollectionPartMetaRejectsInvalidEntries(t *testing.T) {
	for _, entries := range [][]collectionMetaEntry{
		nil, {{ID: "x"}}, {{Revision: "r"}}, {{ID: "x", Revision: "a"}, {ID: "x", Revision: "b"}},
	} {
		if _, err := writeCollectionPartMeta(filepath.Join(t.TempDir(), "invalid.meta"), entries); err == nil {
			t.Fatalf("accepted invalid entries: %+v", entries)
		}
	}
}

func TestCollectionPartMetaCorruption(t *testing.T) {
	path := collectionPartMetaPath(t.TempDir(), 1)
	size, err := writeCollectionPartMeta(path, []collectionMetaEntry{{ID: "b", Revision: "r"}, {ID: "a", Revision: "r"}})
	deltaCheck(t, err)
	good, err := os.ReadFile(path) // #nosec G703
	deltaCheck(t, err)
	for _, test := range []struct {
		name             string
		offset           int
		value            byte
		fixCRC, failOpen bool
	}{
		{name: "checksum", offset: len(good) - 1, value: 's'},
		{name: "empty revision", offset: collectionMetaHeader + 12, fixCRC: true},
		{name: "ID offset", offset: collectionMetaHeader, value: 99, fixCRC: true},
		{name: "repeated slot", offset: collectionMetaHeader + 2*collectionMetaKeySize, fixCRC: true},
		{name: "reversed slots", offset: collectionMetaHeader + 2*collectionMetaKeySize + collectionMetaSlotSize, value: 1, fixCRC: true},
		{name: "key table offset", offset: 16, value: 63, failOpen: true},
		{name: "flags", offset: 12, value: 1, failOpen: true},
		{name: "reserved", offset: 63, value: 1, failOpen: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			bad := bytes.Clone(good)
			bad[test.offset] = test.value
			if test.name == "reversed slots" {
				bad[test.offset-collectionMetaSlotSize] = 0
			}
			if test.fixCRC {
				binary.LittleEndian.PutUint32(bad[48:], crc32.ChecksumIEEE(bad[collectionMetaHeader:]))
			}
			deltaCheck(t, os.WriteFile(path, bad, 0o600)) // #nosec G703
			m, err := openCollectionPartMeta(path, 2, size)
			if test.failOpen {
				deltaCheck(t, m.Close())
				if !errors.Is(err, ErrCollectionCorrupt) {
					t.Fatalf("invalid header: %v", err)
				}
				return
			}
			deltaCheck(t, err)
			deltaCheck(t, m.Close())
			if err := verifyCollectionPartMeta(path, 2, size); !errors.Is(err, ErrCollectionCorrupt) {
				t.Fatalf("accepted a corrupt body: %v", err)
			}
		})
	}
}
