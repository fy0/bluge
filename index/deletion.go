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
	"os"
	"sync"
	"time"
)

type DeletionPolicy interface {
	Commit(snapshot *Snapshot)
	Cleanup(Directory) error
}

// SegmentFileTracker is an optional interface a DeletionPolicy can implement
// to learn about the segment files present in the directory when a writer
// opens. It is only called after every snapshot in the directory was loaded
// successfully, so the set of referenced segments is complete and files not
// referenced by a live snapshot may be removed by Cleanup.
type SegmentFileTracker interface {
	TrackSegmentFiles(ids []uint64)
}

// DeletionBacklog describes items awaiting removal. PendingBytes includes only sizes measured during cleanup.
type DeletionBacklog struct {
	PendingSegments  int
	PendingSnapshots int
	PendingBytes     uint64
	OldestPendingAge time.Duration
	LastRemoveError  string
}

// DeletionBacklogReporter is an optional DeletionPolicy interface for reporting pending removals.
type DeletionBacklogReporter interface {
	Backlog() DeletionBacklog
}

type pendingDeletion struct {
	since time.Time
	size  uint64
}

type KeepNLatestDeletionPolicy struct {
	mu                sync.Mutex
	now               func() time.Time
	n                 int
	liveEpochs        []uint64
	deletableEpochs   []uint64
	liveSegments      map[uint64]map[uint64]struct{}
	knownSegmentFiles map[uint64]struct{}
	pendingSnapshots  map[uint64]pendingDeletion
	pendingSegments   map[uint64]pendingDeletion
	lastRemoveError   string
}

func NewKeepNLatestDeletionPolicy(n int) *KeepNLatestDeletionPolicy {
	return &KeepNLatestDeletionPolicy{
		now:               time.Now,
		n:                 n,
		liveSegments:      make(map[uint64]map[uint64]struct{}),
		knownSegmentFiles: make(map[uint64]struct{}),
		pendingSnapshots:  make(map[uint64]pendingDeletion),
		pendingSegments:   make(map[uint64]pendingDeletion),
	}
}

func (p *KeepNLatestDeletionPolicy) Commit(snapshot *Snapshot) {
	p.mu.Lock()
	defer p.mu.Unlock()

	// build map of segments in this snapshot
	snapshotSegments := make(map[uint64]struct{})
	for _, segment := range snapshot.segment {
		snapshotSegments[segment.id] = struct{}{}
		p.knownSegmentFiles[segment.id] = struct{}{}
		delete(p.pendingSegments, segment.id)
	}

	// add new epoch to the end
	p.liveEpochs = append(p.liveEpochs, snapshot.epoch)
	p.liveSegments[snapshot.epoch] = snapshotSegments

	// trim off epochs no longer needed and track separately
	if len(p.liveEpochs) > p.n {
		newlyDeletable := p.liveEpochs[:len(p.liveEpochs)-p.n]
		p.liveEpochs = p.liveEpochs[len(p.liveEpochs)-p.n:]
		p.deletableEpochs = append(p.deletableEpochs, newlyDeletable...)
		since := p.now()
		for _, epoch := range newlyDeletable {
			p.pendingSnapshots[epoch] = pendingDeletion{since: since}
		}
	}
	p.clearRemoveErrorIfIdle()
}

// TrackSegmentFiles marks the provided segment file ids as known, so that
// cleanupSegments can remove the ones not referenced by any live snapshot.
func (p *KeepNLatestDeletionPolicy) TrackSegmentFiles(ids []uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()

	since := p.now()
	for _, id := range ids {
		if _, known := p.knownSegmentFiles[id]; known {
			continue
		}
		p.knownSegmentFiles[id] = struct{}{}
		p.pendingSegments[id] = pendingDeletion{since: since}
	}
}

func (p *KeepNLatestDeletionPolicy) Cleanup(dir Directory) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.cleanupSnapshots(dir)
	p.cleanupSegments(dir)
	p.clearRemoveErrorIfIdle()
	return nil
}

func (p *KeepNLatestDeletionPolicy) Backlog() DeletionBacklog {
	p.mu.Lock()
	defer p.mu.Unlock()

	backlog := DeletionBacklog{
		PendingSegments:  len(p.pendingSegments),
		PendingSnapshots: len(p.pendingSnapshots),
		LastRemoveError:  p.lastRemoveError,
	}
	now := p.now()
	for _, pending := range [...]map[uint64]pendingDeletion{p.pendingSnapshots, p.pendingSegments} {
		for _, item := range pending {
			backlog.PendingBytes += item.size
			backlog.OldestPendingAge = max(backlog.OldestPendingAge, now.Sub(item.since))
		}
	}
	return backlog
}

func (p *KeepNLatestDeletionPolicy) cleanupSnapshots(dir Directory) {
	var remainingEpochs []uint64
	for _, deletableEpoch := range p.deletableEpochs {
		if !p.removePendingItem(dir, p.pendingSnapshots, ItemKindSnapshot, deletableEpoch) {
			remainingEpochs = append(remainingEpochs, deletableEpoch)
			continue
		}
		segments := p.liveSegments[deletableEpoch]
		delete(p.liveSegments, deletableEpoch)
		since := p.now()
		for id := range segments {
			if !p.segmentIsLive(id) {
				p.pendingSegments[id] = pendingDeletion{since: since}
			}
		}
	}
	p.deletableEpochs = remainingEpochs
}

func (p *KeepNLatestDeletionPolicy) segmentIsLive(id uint64) bool {
	for _, segments := range p.liveSegments {
		if _, exists := segments[id]; exists {
			return true
		}
	}
	return false
}

func (p *KeepNLatestDeletionPolicy) cleanupSegments(dir Directory) {
	for id := range p.pendingSegments {
		if p.removePendingItem(dir, p.pendingSegments, ItemKindSegment, id) {
			delete(p.knownSegmentFiles, id)
		}
	}
}

func (p *KeepNLatestDeletionPolicy) removePendingItem(dir Directory, pending map[uint64]pendingDeletion, kind string, id uint64) bool {
	if err := dir.Remove(kind, id); err != nil && !errors.Is(err, os.ErrNotExist) {
		p.lastRemoveError = err.Error()
		item := pending[id]
		item.size = 0
		if sizer, ok := dir.(itemSizer); ok {
			if size, found := sizer.ItemSize(kind, id); found {
				item.size = size
			}
		}
		pending[id] = item
		return false
	}
	delete(pending, id)
	return true
}

func (p *KeepNLatestDeletionPolicy) clearRemoveErrorIfIdle() {
	if len(p.pendingSnapshots) == 0 && len(p.pendingSegments) == 0 {
		p.lastRemoveError = ""
	}
}
