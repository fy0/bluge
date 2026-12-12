//  Copyright (c) 2020 Couchbase, Inc.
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
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/RoaringBitmap/roaring/v2"

	"github.com/fy0/bluge/internal/fsatomic"
	segment "github.com/fy0/bluge/segment"
)

// ErrBatchPersistUncertain marks a batch that was applied to the in-memory root
// snapshot before persistence returned an error; background retries may still persist it.
var ErrBatchPersistUncertain = errors.New("batch persistence uncertain after introduction")

type Writer struct {
	stats Stats

	// state
	nextSegmentID uint64

	config         Config
	deletionPolicy DeletionPolicy
	directory      Directory
	segPlugin      *SegmentPlugin // segment plug-in in use

	rootLock sync.RWMutex
	root     *Snapshot // holds 1 ref-count on the root

	introductions chan *segmentIntroduction
	analysisChan  chan func()

	rootPersisted      []chan error // closed when root is persisted
	persistedCallbacks []func(error)

	// control/track goroutines
	closeCh      chan struct{}
	asyncTasks   sync.WaitGroup
	asyncStarted bool
	mergeDrains  chan chan error
	persistSyncs chan chan error

	mutationLock sync.RWMutex
	closing      bool

	closeOnce sync.Once
	closeErr  error
}

func validateWriterConfig(config *Config) error {
	if config.NumAnalysisWorkers < 1 {
		return fmt.Errorf("number of analysis workers must be at least 1")
	}
	if config.MergePlanningByBytes && (config.MergePlanOptions.MaxSegmentSize < 1 ||
		config.MergePlanOptions.FloorSegmentSize < 1 ||
		config.MergePlanOptions.FloorSegmentSize > config.MergePlanOptions.MaxSegmentSize) {
		return fmt.Errorf("byte-based merge planning requires 0 < floor size <= maximum size")
	}
	if config.BackgroundRetryInitialDelay == 0 {
		config.BackgroundRetryInitialDelay = defaultBackgroundRetryInitialDelay
	}
	if config.BackgroundRetryMaxDelay == 0 {
		config.BackgroundRetryMaxDelay = defaultBackgroundRetryMaxDelay
	}
	if config.BackgroundRetryInitialDelay < 0 || config.BackgroundRetryMaxDelay < config.BackgroundRetryInitialDelay {
		return fmt.Errorf("background retry delays must be positive with maximum >= initial: initial=%s, maximum=%s",
			config.BackgroundRetryInitialDelay, config.BackgroundRetryMaxDelay)
	}
	return nil
}

func OpenWriter(config Config) (*Writer, error) {
	if err := validateWriterConfig(&config); err != nil {
		return nil, err
	}

	rv := &Writer{
		config:         config,
		deletionPolicy: config.DeletionPolicyFunc(),
		directory:      config.DirectoryFunc(),
		closeCh:        make(chan struct{}),
		mergeDrains:    make(chan chan error),
		persistSyncs:   make(chan chan error),
		analysisChan:   make(chan func()),
	}

	var err error
	rv.segPlugin, err = loadSegmentPlugin(config.supportedSegmentPlugins, config.SegmentType, config.SegmentVersion)
	if err != nil {
		return nil, fmt.Errorf("error loading segment plugin: %v", err)
	}

	rv.root = &Snapshot{
		parent:  rv,
		refs:    1,
		creator: "NewChill",
	}

	err = rv.directory.Setup(false)
	if err != nil {
		return nil, fmt.Errorf("error setting up directory: %w", err)
	}

	err = rv.directory.Lock()
	if err != nil {
		return nil, fmt.Errorf("error getting exclusive access to diretory: %w", err)
	}

	// Load the file list before snapshots, so a failed open cannot delete untracked files.
	existingSegments, err := rv.directory.List(ItemKindSegment)
	if err != nil {
		rv.abortOpen()
		return nil, err
	}
	if len(existingSegments) > 0 {
		rv.nextSegmentID = existingSegments[0]
	}
	rv.nextSegmentID++

	lastPersistedEpoch, nextSnapshotEpoch, err2 := rv.loadSnapshots()
	if err2 != nil {
		rv.abortOpen()
		return nil, err2
	}
	atomic.StoreUint64(&rv.stats.LastPersistedEpoch, lastPersistedEpoch)

	// All snapshots are loaded, so unreferenced files can now be reclaimed.
	if tracker, ok := rv.deletionPolicy.(SegmentFileTracker); ok {
		tracker.TrackSegmentFiles(existingSegments)
	}

	// give deletion policy an opportunity to cleanup now before we begin
	err = rv.deletionPolicy.Cleanup(rv.directory)
	if err != nil {
		_ = rv.Close()
		return nil, fmt.Errorf("error cleaning up on open: %v", err)
	}

	rv.introductions = make(chan *segmentIntroduction)
	persistsCh := make(chan *persistIntroduction)
	mergesCh := make(chan *segmentMerge)
	introducerNotifier := make(watcherChan, 1)
	persistNotifier := make(watcherChan, 1)

	// start async tasks
	rv.asyncTasks.Add(1)
	go rv.introducerLoop(rv.introductions, persistsCh, mergesCh, introducerNotifier, nextSnapshotEpoch)
	rv.asyncTasks.Add(1)
	go rv.persisterLoop(mergesCh, persistsCh, introducerNotifier, persistNotifier, lastPersistedEpoch)
	rv.asyncTasks.Add(1)
	go rv.mergerLoop(mergesCh, persistNotifier)
	rv.asyncStarted = true

	// start the requested number of analysis workers last, so a failed
	// open never leaves them running against a closed closeCh
	for i := 0; i < config.NumAnalysisWorkers; i++ {
		config.GoFunc(func() {
			analysisWorker(rv.analysisChan, rv.closeCh)
		})
	}

	return rv, nil
}

// abortOpen releases the resources acquired by a failed OpenWriter without
// running the deletion policy: the snapshot load was incomplete, so the
// set of referenced files is unknown and nothing may be removed.
func (s *Writer) abortOpen() {
	close(s.closeCh)
	s.asyncTasks.Wait()
	s.replaceRoot(nil, nil, nil)
	_ = s.directory.Unlock()
}

func (s *Writer) loadSnapshots() (lastPersistedEpoch, nextSnapshotEpoch uint64, err error) {
	nextSnapshotEpoch = 1
	snapshotEpochs, err := s.directory.List(ItemKindSnapshot)
	if err != nil {
		return 0, 0, err
	}

	// try and load each snapshot seen
	// walk snapshots backwards (oldest to newest)
	// this allows the deletion policy see each snapshot
	// in the order it was created
	for i := len(snapshotEpochs) - 1; i >= 0; i-- {
		snapshotEpoch := snapshotEpochs[i]
		var indexSnapshot *Snapshot
		indexSnapshot, err = s.loadSnapshot(snapshotEpoch)
		if err != nil {
			// an unreadable snapshot leaves the set of referenced
			// segment files unknown, and continuing would reuse its
			// epoch for new snapshots: fail the open instead of
			// writing over data the unreadable snapshot still needs
			return 0, 0, fmt.Errorf("error loading snapshot epoch %d: %w",
				snapshotEpoch, err)
		}

		lastPersistedEpoch = indexSnapshot.epoch
		nextSnapshotEpoch = indexSnapshot.epoch + 1

		// inform the deletion policy about this commit
		s.deletionPolicy.Commit(indexSnapshot)

		// make this snapshot the root (and retire the previous)
		atomic.StoreUint64(&s.stats.TotFileSegmentsAtRoot, uint64(len(indexSnapshot.segment)))
		s.replaceRoot(indexSnapshot, nil, nil)
	}
	return lastPersistedEpoch, nextSnapshotEpoch, nil
}

func (s *Writer) fireEvent(kind int, dur time.Duration) {
	if s.config.EventCallback != nil {
		atomic.AddUint64(&s.stats.TotEventFired, 1)
		s.config.EventCallback(Event{Kind: kind, Chill: s, Duration: dur})
		atomic.AddUint64(&s.stats.TotEventReturned, 1)
	}
}

func (s *Writer) fireAsyncError(err error) {
	if s.config.AsyncError != nil {
		s.config.AsyncError(err)
	}
	atomic.AddUint64(&s.stats.TotOnErrors, 1)
}

// DeletionBacklog reports pending removals if the deletion policy supports it.
func (s *Writer) DeletionBacklog() DeletionBacklog {
	if reporter, ok := s.deletionPolicy.(DeletionBacklogReporter); ok {
		return reporter.Backlog()
	}
	return DeletionBacklog{}
}

func (s *Writer) Close() error {
	s.closeOnce.Do(func() {
		s.closeErr = s.close()
	})
	return s.closeErr
}

func (s *Writer) close() (err error) {
	s.mutationLock.Lock()
	defer s.mutationLock.Unlock()
	s.closing = true

	startTime := time.Now()
	defer func() {
		s.fireEvent(EventKindClose, time.Since(startTime))
	}()

	s.fireEvent(EventKindCloseStart, 0)

	// Persisting unsafe batches can introduce a new disk-backed root. Drain on
	// both sides of the persister barrier so that root is planned as well.
	var drainErr error
	if s.asyncStarted {
		drainErr = s.drainMerges()
		if drainErr == nil {
			drainErr = s.syncPersister()
		}
		if drainErr == nil {
			drainErr = s.drainMerges()
		}
		if drainErr == nil {
			drainErr = s.syncPersister()
		}
	}

	// signal to async tasks we want to close
	close(s.closeCh)
	// wait for them to close
	s.asyncTasks.Wait()

	s.replaceRoot(nil, nil, nil)

	cleanupErr := s.deletionPolicy.Cleanup(s.directory)

	err = s.directory.Unlock()
	if err != nil {
		return err
	}
	if drainErr != nil {
		return drainErr
	}
	if cleanupErr != nil {
		return cleanupErr
	}

	return nil
}

func (s *Writer) drainMerges() error {
	done := make(chan error, 1)
	s.mergeDrains <- done
	return <-done
}

func (s *Writer) syncPersister() error {
	done := make(chan error, 1)
	s.persistSyncs <- done
	return <-done
}

// SyncSnapshot prevents an epoch acquired from this writer from being reused after a restart.
func (s *Writer) SyncSnapshot(epoch uint64) error {
	if atomic.LoadUint64(&s.stats.LastPersistedEpoch) >= epoch {
		return nil
	}
	s.mutationLock.RLock()
	defer s.mutationLock.RUnlock()
	if s.closing {
		return segment.ErrClosed
	}
	return s.syncPersister()
}

// Batch applies a batch of changes to the index atomically
func (s *Writer) Batch(batch *Batch) (err error) {
	s.mutationLock.RLock()
	if s.closing {
		s.mutationLock.RUnlock()
		return segment.ErrClosed
	}

	start := time.Now()

	defer func() {
		s.fireEvent(EventKindBatchIntroduction, time.Since(start))
	}()
	defer s.mutationLock.RUnlock()

	var numUpdates = len(batch.documents)
	var numDeletes = len(batch.ids)

	for i, doc := range batch.documents {
		if doc == nil {
			return fmt.Errorf("batch contains nil document at index %d", i)
		}
	}

	var allDocsAnalyzed sync.WaitGroup

	for _, doc := range batch.documents {
		allDocsAnalyzed.Add(1)
		doc := doc // capture variable
		aw := func() {
			doc.Analyze()
			allDocsAnalyzed.Done()
		}
		// put the work on the queue
		s.analysisChan <- aw
	}

	allDocsAnalyzed.Wait()

	atomic.AddUint64(&s.stats.TotAnalysisTime, uint64(time.Since(start)))

	indexStart := time.Now()

	// notify handlers that we're about to introduce a segment
	s.fireEvent(EventKindBatchIntroductionStart, 0)

	var newSegment *segmentWrapper
	var bufBytes uint64
	if numUpdates > 0 {
		newSegment, bufBytes, err = s.newSegment(batch.documents)
		if err != nil {
			return err
		}
		atomic.AddUint64(&s.stats.newSegBufBytesAdded, bufBytes)
	} else {
		atomic.AddUint64(&s.stats.TotBatchesEmpty, 1)
	}

	err = s.prepareSegment(newSegment, batch.ids, nil, batch.PersistedCallback())
	if err != nil {
		if newSegment != nil {
			_ = newSegment.Close()
		}
		atomic.AddUint64(&s.stats.TotOnErrors, 1)
	} else {
		atomic.AddUint64(&s.stats.TotUpdates, uint64(numUpdates))
		atomic.AddUint64(&s.stats.TotDeletes, uint64(numDeletes))
		atomic.AddUint64(&s.stats.TotBatches, 1)
	}

	atomic.AddUint64(&s.stats.newSegBufBytesRemoved, bufBytes)
	atomic.AddUint64(&s.stats.TotIndexTime, uint64(time.Since(indexStart)))

	return err
}

func (s *Writer) prepareSegment(newSegment *segmentWrapper, idTerms []segment.Term,
	internalOps map[string][]byte, persistedCallback func(error)) error {
	// new introduction
	introduction := &segmentIntroduction{
		id:                atomic.AddUint64(&s.nextSegmentID, 1),
		data:              newSegment,
		idTerms:           idTerms,
		internal:          internalOps,
		applied:           make(chan error),
		persistedCallback: persistedCallback,
	}

	if !s.config.UnsafeBatch {
		introduction.persisted = make(chan error, 1)
	}

	// optimistically prepare obsoletes outside of rootLock
	if len(idTerms) > 0 {
		root := s.currentSnapshot()
		if root == nil {
			return segment.ErrClosed
		}
		defer func() { _ = root.Close() }()
		introduction.obsoletes = make(map[uint64]*roaring.Bitmap, len(root.segment))
		for _, seg := range root.segment {
			delta, err := seg.segment.DocsMatchingTerms(idTerms)
			if err != nil {
				return err
			}
			introduction.obsoletes[seg.id] = delta
		}
	}

	introStartTime := time.Now()

	s.introductions <- introduction

	// block until this segment is applied
	err := <-introduction.applied
	if err != nil {
		return err
	}

	if introduction.persisted != nil {
		err = <-introduction.persisted
		if err != nil {
			err = fmt.Errorf("%w: %w", ErrBatchPersistUncertain, err)
		}
	}

	introTime := uint64(time.Since(introStartTime))
	atomic.AddUint64(&s.stats.TotBatchIntroTime, introTime)
	if atomic.LoadUint64(&s.stats.MaxBatchIntroTime) < introTime {
		atomic.StoreUint64(&s.stats.MaxBatchIntroTime, introTime)
	}

	return err
}

// Reader returns a low-level accessor on the index data. Close it to
// release associated resources.
func (s *Writer) Reader() (*Snapshot, error) {
	snapshot := s.currentSnapshot()
	if snapshot == nil {
		return nil, segment.ErrClosed
	}
	return snapshot, nil
}

func (s *Writer) MemoryUsed() (memUsed uint64) {
	indexSnapshot := s.currentSnapshot()
	if indexSnapshot == nil {
		return 0
	}

	defer func() {
		_ = indexSnapshot.Close()
	}()

	// Account for current root snapshot overhead
	memUsed += uint64(indexSnapshot.Size())

	// Account for snapshot that the persister may be working on
	persistEpoch := atomic.LoadUint64(&s.stats.persistEpoch)
	persistSnapshotSize := atomic.LoadUint64(&s.stats.persistSnapshotSize)
	if persistEpoch != 0 && indexSnapshot.epoch > persistEpoch {
		// the snapshot that the persister is working on isn't the same as
		// the current snapshot
		memUsed += persistSnapshotSize
	}

	// Account for snapshot that the merger may be working on
	mergeEpoch := atomic.LoadUint64(&s.stats.mergeEpoch)
	mergeSnapshotSize := atomic.LoadUint64(&s.stats.mergeSnapshotSize)
	if mergeEpoch != 0 && indexSnapshot.epoch > mergeEpoch {
		// the snapshot that the merger is working on isn't the same as
		// the current snapshot
		memUsed += mergeSnapshotSize
	}

	memUsed += atomic.LoadUint64(&s.stats.newSegBufBytesAdded) -
		atomic.LoadUint64(&s.stats.newSegBufBytesRemoved)

	memUsed += atomic.LoadUint64(&s.stats.analysisBytesAdded) -
		atomic.LoadUint64(&s.stats.analysisBytesRemoved)

	return memUsed
}

func (s *Writer) currentSnapshot() *Snapshot {
	s.rootLock.RLock()
	var rv *Snapshot
	if s.root != nil {
		rv = s.root
		if rv != nil {
			rv.addRef()
		}
	}
	s.rootLock.RUnlock()
	return rv
}

func (s *Writer) currentEpoch() uint64 {
	indexSnapshot := s.currentSnapshot()
	var rv uint64
	if indexSnapshot != nil {
		rv = indexSnapshot.epoch
		_ = indexSnapshot.Close()
	}
	return rv
}

func OpenReader(config Config) (*Snapshot, error) {
	parent := &Writer{
		config:    config,
		directory: config.DirectoryFunc(),
	}

	var err error
	parent.segPlugin, err = loadSegmentPlugin(config.supportedSegmentPlugins,
		config.SegmentType, config.SegmentVersion)
	if err != nil {
		return nil, fmt.Errorf("error loadign segment plugin: %v", err)
	}

	err = parent.directory.Setup(true)
	if err != nil {
		return nil, fmt.Errorf("error setting up directory: %w", err)
	}

	snapshotEpochs, err := parent.directory.List(ItemKindSnapshot)
	if err != nil {
		return nil, err
	}

	if len(snapshotEpochs) == 0 {
		return nil, fmt.Errorf("unable to find a usable snapshot")
	}
	epoch := snapshotEpochs[0]
	for {
		snapshot, err := parent.loadSnapshot(epoch)
		if err == nil {
			snapshot.standalone = true
			return snapshot, nil
		}
		if !errors.Is(err, os.ErrNotExist) && !fsatomic.ReadConflict(err) {
			return nil, err
		}
		current, listErr := parent.directory.List(ItemKindSnapshot)
		if listErr != nil {
			return nil, listErr
		}
		if len(current) == 0 || current[0] <= epoch {
			return nil, err
		}
		epoch = current[0]
	}
}

func (s *Writer) loadSnapshot(epoch uint64) (*Snapshot, error) {
	snapshot := &Snapshot{
		parent:  s,
		epoch:   epoch,
		refs:    1,
		creator: "loadSnapshot",
	}

	data, closer, err := s.directory.Load(ItemKindSnapshot, epoch)
	if err != nil {
		return nil, fmt.Errorf("error loading snapshot %d from directory: %w", epoch, err)
	}
	// Keep the snapshot locked until every referenced segment is pinned.
	err = s.readSnapshotData(snapshot, data)
	if err == nil {
		err = s.loadSnapshotSegments(snapshot)
	}
	if closer != nil {
		err = errors.Join(err, closer.Close())
	}
	if err != nil {
		return nil, errors.Join(err, snapshot.Close())
	}
	return snapshot, nil
}

func (s *Writer) readSnapshotData(snapshot *Snapshot, data *segment.Data) error {
	if data.Len() < crcWidth {
		return fmt.Errorf("truncated snapshot %d: missing CRC footer", snapshot.epoch)
	}
	end := data.Len() - crcWidth
	payload := io.LimitReader(data.Reader(), int64(end))
	var checksum *countHashReader
	if s.config.ValidateSnapshotCRC {
		checksum = newCountHashReader(payload)
		payload = checksum
	}
	read, parseErr := snapshot.ReadFrom(payload)
	if checksum != nil {
		if _, err := io.Copy(io.Discard, checksum); err != nil {
			return fmt.Errorf("error reading snapshot %d for CRC: %w", snapshot.epoch, err)
		}
		fileCRCBytes, err := data.Read(end, data.Len())
		if err != nil {
			return fmt.Errorf("error reading snapshot %d CRC: %w", snapshot.epoch, err)
		}
		fileCRC := binary.BigEndian.Uint32(fileCRCBytes)
		if computedCRC := checksum.Sum32(); computedCRC != fileCRC {
			return fmt.Errorf("CRC mismatch loading snapshot %d: computed: %x file: %x",
				snapshot.epoch, computedCRC, fileCRC)
		}
	}
	if parseErr != nil {
		return parseErr
	}
	if read != int64(end) {
		return fmt.Errorf("snapshot %d has trailing bytes after the last segment record", snapshot.epoch)
	}
	return nil
}

func (s *Writer) loadSnapshotSegments(snapshot *Snapshot) error {
	var running uint64
	for _, segSnapshot := range snapshot.segment {
		segPlugin, err := loadSegmentPlugin(s.config.supportedSegmentPlugins, segSnapshot.segmentType, segSnapshot.segmentVersion)
		if err != nil {
			return fmt.Errorf("error loading required segment plugin: %w", err)
		}
		segSnapshot.segment, err = s.loadSegment(segSnapshot.id, segPlugin)
		if err != nil {
			return fmt.Errorf("error opening segment %d: %w", segSnapshot.id, err)
		}
		if err := validateSnapshotDeleted(segSnapshot); err != nil {
			return err
		}

		snapshot.offsets = append(snapshot.offsets, running)
		running += segSnapshot.segment.Count()
	}

	return nil
}

func validateSnapshotDeleted(segSnapshot *segmentSnapshot) error {
	if segSnapshot.deleted == nil {
		return nil
	}
	if err := segSnapshot.deleted.Validate(); err != nil {
		return fmt.Errorf("error validating deleted bitmap for segment %d: %w", segSnapshot.id, err)
	}
	if !segSnapshot.deleted.IsEmpty() && uint64(segSnapshot.deleted.Maximum()) >= segSnapshot.segment.Count() {
		return fmt.Errorf("deleted document %d out of bounds for segment %d (count %d)",
			segSnapshot.deleted.Maximum(), segSnapshot.id, segSnapshot.segment.Count())
	}
	return nil
}

func validateSegmentData(validate bool, id uint64, data *segment.Data, plugin *SegmentPlugin) error {
	if !validate || plugin.Validate == nil {
		return nil
	}
	if err := plugin.Validate(data); err != nil {
		return fmt.Errorf("error validating segment %d: %w", id, err)
	}
	return nil
}

func (s *Writer) loadSegment(id uint64, plugin *SegmentPlugin) (*segmentWrapper, error) {
	data, closer, err := s.directory.Load(ItemKindSegment, id)
	if err != nil {
		return nil, fmt.Errorf("error loading segment %d from directory: %w", id, err)
	}
	if err := validateSegmentData(s.config.ValidateSegmentCRC, id, data, plugin); err != nil {
		if closer != nil {
			err = errors.Join(err, closer.Close())
		}
		return nil, err
	}
	seg, err := plugin.Load(data)
	if err != nil {
		if closer != nil {
			_ = closer.Close()
		}
		return nil, fmt.Errorf("error loading segment %d: %w", id, err)
	}
	return &segmentWrapper{
		Segment:      seg,
		encodedBytes: int64(data.Len()),
		refCounter: &closeOnLastRefCounter{
			closer: closer,
			refs:   1,
		},
		persisted: true,
	}, nil
}

func analysisWorker(q chan func(), closeCh chan struct{}) {
	for {
		select {
		case <-closeCh:
			return
		case w := <-q:
			w()
		}
	}
}
