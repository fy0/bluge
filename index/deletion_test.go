//  Copyright (c) 2020 The Bluge Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// 		http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package index

import (
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"sync"
	"testing"
	"time"
)

func TestDeletableEpochs(t *testing.T) {
	tests := []struct {
		name            string
		n               int
		knownEpochs     []uint64
		deletableEpochs []uint64
	}{
		{
			name:            "empty",
			n:               1,
			knownEpochs:     nil,
			deletableEpochs: nil,
		},
		{
			name:            "one",
			n:               1,
			knownEpochs:     []uint64{1},
			deletableEpochs: nil,
		},
		{
			name:            "many",
			n:               1,
			knownEpochs:     []uint64{1, 2, 3, 4},
			deletableEpochs: []uint64{1, 2, 3},
		},
	}

	for _, test := range tests {
		test := test
		t.Run(fmt.Sprintf("%s-%d", test.name, test.n), func(t *testing.T) {
			policy := NewKeepNLatestDeletionPolicy(test.n)
			for _, epoch := range test.knownEpochs {
				policy.Commit(&Snapshot{epoch: epoch})
			}
			if !reflect.DeepEqual(policy.deletableEpochs, test.deletableEpochs) {
				t.Errorf("expected deletable: %#v, got %#v", test.deletableEpochs, policy.deletableEpochs)
			}
		})
	}
}

// removeRecordingDirectory records segment Remove calls; all other
// Directory methods are unused by KeepNLatestDeletionPolicy.Cleanup.
type removeRecordingDirectory struct {
	Directory
	removed []uint64
}

func (d *removeRecordingDirectory) Remove(kind string, id uint64) error {
	if kind == ItemKindSegment {
		d.removed = append(d.removed, id)
	}
	return nil
}

// TestKeepNLatestTrackSegmentFiles verifies that segment files reported at
// open are removed by Cleanup only when no retained snapshot references
// them.
func TestKeepNLatestTrackSegmentFiles(t *testing.T) {
	dir := &removeRecordingDirectory{}
	policy := NewKeepNLatestDeletionPolicy(1)
	policy.Commit(&Snapshot{epoch: 1, segment: []*segmentSnapshot{{id: 7}}})
	policy.TrackSegmentFiles([]uint64{7, 8, 9})
	// age epoch 1 out of the retained window so segment 7 is no longer
	// referenced by a live snapshot
	policy.Commit(&Snapshot{epoch: 2, segment: []*segmentSnapshot{{id: 10}}})
	if err := policy.Cleanup(dir); err != nil {
		t.Fatal(err)
	}
	removed := map[uint64]bool{}
	for _, id := range dir.removed {
		removed[id] = true
	}
	if len(removed) != 3 || !removed[7] || !removed[8] || !removed[9] {
		t.Fatalf("expected segments 7, 8 and 9 removed, got %v", dir.removed)
	}
}

type backlogItemKey struct {
	kind string
	id   uint64
}

type backlogTestDirectory struct {
	Directory
	failures  map[backlogItemKey]error
	sizes     map[backlogItemKey]uint64
	sizeCalls int
}

func (d *backlogTestDirectory) Remove(kind string, id uint64) error {
	return d.failures[backlogItemKey{kind, id}]
}

func (d *backlogTestDirectory) ItemSize(kind string, id uint64) (uint64, bool) {
	d.sizeCalls++
	size, ok := d.sizes[backlogItemKey{kind, id}]
	return size, ok
}

func TestKeepNLatestDeletionBacklog(t *testing.T) {
	snapshot := backlogItemKey{ItemKindSnapshot, 1}
	orphan := backlogItemKey{ItemKindSegment, 8}
	retained := backlogItemKey{ItemKindSegment, 7}
	segmentErr := errors.New("segment remove failed")
	dir := &backlogTestDirectory{
		failures: map[backlogItemKey]error{snapshot: errors.New("snapshot remove failed"), orphan: segmentErr, retained: segmentErr},
		sizes:    map[backlogItemKey]uint64{snapshot: 20, orphan: 30, retained: 70},
	}
	policy := NewKeepNLatestDeletionPolicy(1)
	start := time.Unix(100, 0)
	now := start
	policy.now = func() time.Time { return now }
	policy.Commit(&Snapshot{epoch: 1, segment: []*segmentSnapshot{{id: retained.id}}})
	policy.TrackSegmentFiles([]uint64{retained.id, orphan.id})
	now = start.Add(2 * time.Second)
	policy.TrackSegmentFiles([]uint64{orphan.id})
	policy.Commit(&Snapshot{epoch: 2, segment: []*segmentSnapshot{{id: 10}}})
	assertDeletionBacklog(t, policy.Backlog(), DeletionBacklog{
		PendingSegments: 1, PendingSnapshots: 1, OldestPendingAge: 2 * time.Second,
	})
	if err := policy.Cleanup(dir); err != nil {
		t.Fatal(err)
	}
	now = start.Add(5 * time.Second)
	assertDeletionBacklog(t, policy.Backlog(), DeletionBacklog{
		PendingSegments: 1, PendingSnapshots: 1, PendingBytes: 50, OldestPendingAge: 5 * time.Second,
		LastRemoveError: segmentErr.Error(),
	})
	if dir.sizeCalls != 2 {
		t.Fatalf("size lookups: got %d, want 2", dir.sizeCalls)
	}
	now = start.Add(-time.Second)
	if age := policy.Backlog().OldestPendingAge; age != 0 {
		t.Fatalf("age after clock rollback: got %v, want 0", age)
	}

	now = start.Add(6 * time.Second)
	delete(dir.failures, snapshot)
	delete(dir.failures, orphan)
	if err := policy.Cleanup(dir); err != nil {
		t.Fatal(err)
	}
	now = start.Add(7 * time.Second)
	assertDeletionBacklog(t, policy.Backlog(), DeletionBacklog{
		PendingSegments: 1, PendingBytes: 70, OldestPendingAge: time.Second, LastRemoveError: segmentErr.Error(),
	})
	delete(dir.failures, retained)
	if err := policy.Cleanup(dir); err != nil {
		t.Fatal(err)
	}
	assertDeletionBacklog(t, policy.Backlog(), DeletionBacklog{})

	// Missing files on disk must be treated as already removed rather than stuck forever.
	dir.failures[orphan] = os.ErrNotExist
	policy.TrackSegmentFiles([]uint64{orphan.id})
	if err := policy.Cleanup(dir); err != nil {
		t.Fatal(err)
	}
	assertDeletionBacklog(t, policy.Backlog(), DeletionBacklog{})
}

func TestKeepNLatestDeletionBacklogDropsReferencedSegment(t *testing.T) {
	const id = 7
	item := backlogItemKey{ItemKindSegment, id}
	removeErr := errors.New("segment remove blocked")
	dir := &backlogTestDirectory{
		failures: map[backlogItemKey]error{item: removeErr},
		sizes:    map[backlogItemKey]uint64{item: 20},
	}
	policy := NewKeepNLatestDeletionPolicy(1)
	policy.now = func() time.Time { return time.Unix(100, 0) }
	policy.TrackSegmentFiles([]uint64{id})
	if err := policy.Cleanup(dir); err != nil {
		t.Fatal(err)
	}
	assertDeletionBacklog(t, policy.Backlog(), DeletionBacklog{PendingSegments: 1, PendingBytes: 20, LastRemoveError: removeErr.Error()})
	policy.Commit(&Snapshot{epoch: 1, segment: []*segmentSnapshot{{id: id}}})
	assertDeletionBacklog(t, policy.Backlog(), DeletionBacklog{})
}

func TestKeepNLatestDeletionBacklogConcurrent(t *testing.T) {
	policy := NewKeepNLatestDeletionPolicy(1)
	dir := &removeRecordingDirectory{}
	work := []func(){
		func() {
			for id := uint64(1); id <= 100; id++ {
				policy.Commit(&Snapshot{epoch: id, segment: []*segmentSnapshot{{id: id}}})
			}
		},
		func() {
			for id := uint64(101); id <= 200; id++ {
				policy.TrackSegmentFiles([]uint64{id})
			}
		},
		func() {
			for range 100 {
				if err := policy.Cleanup(dir); err != nil {
					t.Error(err)
				}
			}
		},
		func() {
			for range 100 {
				policy.Backlog()
			}
		},
	}
	var workers sync.WaitGroup
	start := make(chan struct{})
	workers.Add(len(work))
	for _, run := range work {
		go func() {
			defer workers.Done()
			<-start
			run()
		}()
	}
	close(start)
	workers.Wait()
	if err := policy.Cleanup(dir); err != nil {
		t.Fatal(err)
	}
	assertDeletionBacklog(t, policy.Backlog(), DeletionBacklog{})
}

type backlogFileSystemDirectory struct {
	*FileSystemDirectory
	removeErr error
}

func (d *backlogFileSystemDirectory) Remove(string, uint64) error {
	return d.removeErr
}

func TestFileSystemWriterDeletionBacklog(t *testing.T) {
	const payload = "segment contents"
	const id = 7
	fs := NewFileSystemDirectory(t.TempDir())
	write := directoryWriteFunc(func(w io.Writer) (int64, error) {
		written, err := io.WriteString(w, payload)
		return int64(written), err
	})
	for _, kind := range []string{ItemKindSegment, ItemKindSnapshot} {
		if err := fs.Persist(kind, id, write, nil); err != nil {
			t.Fatal(err)
		}
		if size, ok := fs.ItemSize(kind, id); !ok || size != uint64(len(payload)) {
			t.Fatalf("%s size: got %d, %t; want %d, true", kind, size, ok, len(payload))
		}
	}
	if err := fs.Remove(ItemKindSnapshot, id); err != nil {
		t.Fatal(err)
	}
	if size, ok := fs.ItemSize(ItemKindSnapshot, id); ok || size != 0 {
		t.Fatalf("missing snapshot size: got %d, %t; want 0, false", size, ok)
	}
	dir := &backlogFileSystemDirectory{FileSystemDirectory: fs, removeErr: errors.New("locked file")}
	writer, err := OpenWriter(DefaultConfigWithDirectory(func() Directory { return dir }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := writer.Close(); err != nil {
			t.Error(err)
		}
	})
	got := writer.DeletionBacklog()
	if got.PendingSegments != 1 || got.PendingSnapshots != 0 || got.PendingBytes != uint64(len(payload)) ||
		got.LastRemoveError != dir.removeErr.Error() {
		t.Fatalf("unexpected file-system backlog: %+v", got)
	}
}

func assertDeletionBacklog(t *testing.T, got, want DeletionBacklog) {
	t.Helper()
	if got != want {
		t.Fatalf("backlog: got %+v, want %+v", got, want)
	}
}
