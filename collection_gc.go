// Copyright (c) 2026 The Bluge Authors.
// Licensed under the Apache License, Version 2.0.

package bluge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/fy0/bluge/index/lock"
	"github.com/fy0/bluge/internal/fsatomic"
)

// Counts include completed removals when maintenance returns an error.
type CollectionMaintenance struct {
	RemovedGenerations int
	PinnedGenerations  int
	RemovedFiles       int
	RemovedBytes       int64
}

const (
	collectionLeasePrefix = "lease-"
	collectionLeaseSuffix = ".lock"
)

func (c *Collection) Maintain(ctx context.Context, spaceIDs ...string) (CollectionMaintenance, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.check(); err != nil {
		return CollectionMaintenance{}, err
	}
	result, err := maintainCollection(ctx, c.config, c.corpus, spaceIDs...)
	c.maintenanceErr = err
	return result, err
}

// A committed generation remains successful when its later cleanup fails.
func (c *Collection) LastMaintenanceError() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.maintenanceErr
}

func MaintainCollection(ctx context.Context, config CollectionConfig, spaceIDs ...string) (CollectionMaintenance, error) {
	config, err := config.normalized()
	if err != nil {
		return CollectionMaintenance{}, err
	}
	l, err := lock.OpenExclusive(filepath.Join(config.Path, "collection.lock"), os.O_RDWR, 0)
	if err != nil {
		return CollectionMaintenance{}, err
	}
	defer l.Close()
	m, err := loadCollectionManifest(config, false)
	if err != nil {
		return CollectionMaintenance{}, err
	}
	return maintainCollection(ctx, config, m.CorpusID, spaceIDs...)
}

func VerifyCollection(ctx context.Context, config CollectionConfig, spaceIDs ...string) error {
	config, err := config.normalized()
	if err != nil {
		return err
	}
	gate, err := lockCollectionCoordinator(ctx, config.Path)
	if err != nil {
		return err
	}
	defer gate.Close()
	m, err := loadCollectionManifest(config, false)
	if err != nil {
		return err
	}
	spaces, err := loadCollectionSpaces(config.Path, m.CorpusID, spaceIDs...)
	if err != nil {
		return err
	}
	for _, space := range spaces {
		dir := collectionSpacePath(config.Path, space.Spec.ID)
		verified := make(map[uint64]bool)
		for _, generation := range space.Generations {
			if err := verifyCollectionGeneration(ctx, dir, space, generation, verified); err != nil {
				return fmt.Errorf("verify %s generation %d: %w", space.Spec.ID, generation.ID, err)
			}
		}
	}
	return nil
}

func verifyCollectionGeneration(ctx context.Context, dir string, space collectionSpace,
	generation collectionGenerationState, verified map[uint64]bool) error {
	for _, part := range generation.Parts {
		if err := collectionContextError(ctx); err != nil {
			return err
		}
		if !verified[part.ID] {
			if err := verifyCollectionPart(dir, space, part); err != nil {
				return err
			}
			verified[part.ID] = true
		}
	}
	if err := collectionContextError(ctx); err != nil {
		return err
	}
	_, err := readCollectionDelta(ctx, dir, space.Spec.Dims, generation)
	return err
}

// The coordinator inode is permanent and covers discovery, pinning and retirement.
// Removing a lease inode requires the coordinator and an exclusive lease.
func lockCollectionCoordinator(ctx context.Context, root string) (lock.LockedFile, error) {
	for {
		if err := collectionContextError(ctx); err != nil {
			return nil, err
		}
		l, err := lock.OpenExclusive(filepath.Join(root, "generations.lock"), os.O_CREATE|os.O_RDWR, 0o600)
		if err == nil || !fsatomic.LockBusy(err) {
			return l, err
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func collectionLeasePath(dir string, generation uint64) string {
	return filepath.Join(dir, fmt.Sprintf(collectionLeasePrefix+"%020d"+collectionLeaseSuffix, generation))
}

func pinCollectionSpaces(config CollectionConfig, spaces map[string]collectionSpace) ([]lock.LockedFile, error) {
	var leases []lock.LockedFile
	for _, space := range spaces {
		generation := space.active().ID
		if generation == 0 {
			continue
		}
		path := collectionLeasePath(collectionSpacePath(config.Path, space.Spec.ID), generation)
		l, err := lock.OpenShared(path, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return leases, err
		}
		leases = append(leases, l)
	}
	return leases, nil
}

func closeCollectionLeases(leases []lock.LockedFile) error {
	var err error
	for _, l := range leases {
		err = errors.Join(err, l.Close())
	}
	return err
}

func collectionFileID(name string) (string, uint64, error) {
	var kind, suffix string
	switch {
	case strings.HasPrefix(name, collectionPartPrefix):
		kind, suffix = collectionPartPrefix, collectionVecSuffix
		if strings.HasSuffix(name, collectionMetaSuffix) {
			suffix = collectionMetaSuffix
		} else if strings.HasSuffix(name, collectionRescoreSuffix) {
			suffix = collectionRescoreSuffix
		}
	case strings.HasPrefix(name, collectionLeasePrefix):
		kind, suffix = collectionLeasePrefix, collectionLeaseSuffix
	case strings.HasPrefix(name, collectionDeltaPrefix):
		kind, suffix = collectionDeltaPrefix, collectionDeltaSuffix
	default:
		return "", 0, nil
	}
	raw, hasSuffix := strings.CutSuffix(name[len(kind):], suffix)
	n, err := strconv.ParseUint(raw, 10, 64)
	if !hasSuffix || err != nil || len(raw) != 20 || n == 0 {
		return kind, 0, fmt.Errorf("%w: invalid collection filename %q", ErrCollectionCorrupt, name)
	}
	return kind, n, nil
}

func maintainCollection(ctx context.Context, config CollectionConfig, corpus string,
	spaceIDs ...string) (result CollectionMaintenance, retErr error) {
	gate, err := lockCollectionCoordinator(ctx, config.Path)
	if err != nil {
		return result, err
	}
	defer func() { retErr = errors.Join(retErr, gate.Close()) }()
	manifest, err := loadCollectionManifest(config, false)
	if err != nil {
		return result, fmt.Errorf("%w: collection manifest: %w", ErrCollectionCorrupt, err)
	}
	if manifest.CorpusID != corpus {
		return result, fmt.Errorf("%w: collection manifest changed", ErrCollectionCorrupt)
	}
	spaces, err := loadCollectionSpaces(config.Path, corpus, spaceIDs...)
	if err != nil {
		return result, err
	}
	if err := checkCollectionPayloads(ctx, config.Path, spaces); err != nil {
		return result, err
	}
	for _, spec := range sortedCollectionSpecs(spaces) {
		space := spaces[spec.ID]
		if err := retireCollectionGenerations(ctx, config, &space, &result); err != nil {
			return result, err
		}
		spaces[spec.ID] = space
	}
	err = sweepCollectionFiles(ctx, config.Path, spaces, len(spaceIDs) != 0, &result)
	return result, err
}

func checkCollectionPayloads(ctx context.Context, root string, spaces map[string]collectionSpace) error {
	for id, space := range spaces {
		dir := collectionSpacePath(root, id)
		checked := make(map[uint64]bool)
		for _, g := range space.Generations {
			if err := collectionContextError(ctx); err != nil {
				return err
			}
			if err := checkCollectionGenerationFiles(ctx, dir, g, checked); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkCollectionGenerationFiles(ctx context.Context, dir string, g collectionGenerationState, checked map[uint64]bool) error {
	for _, ref := range g.Parts {
		if err := collectionContextError(ctx); err != nil {
			return err
		}
		if checked[ref.ID] {
			continue
		}
		if err := checkCollectionPayload(collectionPartVecPath(dir, ref.ID), ref.VecSize, false); err != nil {
			return err
		}
		if err := checkCollectionPayload(collectionPartMetaPath(dir, ref.ID), ref.MetaSize, false); err != nil {
			return err
		}
		if ref.RescoreSize > 0 {
			if err := checkCollectionPayload(collectionPartRescorePath(dir, ref.ID), ref.RescoreSize, false); err != nil {
				return err
			}
		}
		checked[ref.ID] = true
	}
	if g.DeltaLength > 0 {
		return checkCollectionPayload(collectionDeltaPath(dir, g.ID), g.DeltaLength, true)
	}
	return nil
}

func checkCollectionPayload(path string, size int64, allowTail bool) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrCollectionCorrupt, err)
	}
	if !info.Mode().IsRegular() || info.Size() < size || (!allowTail && info.Size() != size) {
		return fmt.Errorf("%w: invalid payload size or mode: %s", ErrCollectionCorrupt, path)
	}
	return nil
}

func sweepCollectionFiles(ctx context.Context, root string, spaces map[string]collectionSpace,
	selected bool, result *CollectionMaintenance) error {
	// The writer and coordinator locks exclude staging writes and reader discovery.
	var dirs []string
	if selected {
		for id := range spaces {
			dirs = append(dirs, collectionSpacePath(root, id))
		}
	} else {
		dirs = append(dirs, root)
		entries, err := os.ReadDir(filepath.Join(root, "vectors"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		for _, e := range entries {
			if e.IsDir() && strings.HasPrefix(e.Name(), "space-") {
				dirs = append(dirs, filepath.Join(root, "vectors", e.Name()))
			}
		}
	}
	for _, dir := range dirs {
		var generations []collectionGenerationState
		if dir != root {
			generations = spaces[strings.TrimPrefix(filepath.Base(dir), "space-")].Generations
		}
		if err := sweepCollectionDirectory(ctx, dir, generations, result); err != nil {
			return err
		}
	}
	return nil
}

// The caller holds the writer and coordinator locks throughout retirement.
func retireCollectionGenerations(ctx context.Context, config CollectionConfig,
	space *collectionSpace, result *CollectionMaintenance) (retErr error) {
	dir := collectionSpacePath(config.Path, space.Spec.ID)
	retire := make(map[uint64]bool)
	var leases []lock.LockedFile
	defer func() { retErr = errors.Join(retErr, closeCollectionLeases(leases)) }()
	for _, g := range space.Generations[:max(0, len(space.Generations)-1)] {
		if err := collectionContextError(ctx); err != nil {
			return err
		}
		lease, err := lock.OpenExclusive(collectionLeasePath(dir, g.ID), os.O_CREATE|os.O_RDWR, 0o600)
		if fsatomic.LockBusy(err) {
			result.PinnedGenerations++
			continue
		}
		if err != nil {
			return err
		}
		leases = append(leases, lease)
		retire[g.ID] = true
	}
	if len(retire) == 0 {
		return nil
	}
	generations := space.Generations
	space.Generations = make([]collectionGenerationState, 0, len(generations)-len(retire))
	for _, g := range generations {
		if !retire[g.ID] {
			space.Generations = append(space.Generations, g)
		}
	}
	if err := writeCollectionSpace(dir, space); err != nil {
		return err
	}
	result.RemovedGenerations += len(retire)
	return nil
}

// Check every orphan lease before deleting any files in this directory. The
// coordinator prevents new readers from acquiring leases during the sweep.
func checkCollectionOrphanLeases(dir string, entries []os.DirEntry, committed map[uint64]bool) error {
	for _, e := range entries {
		kind, n, err := collectionFileID(e.Name())
		if err != nil {
			return err
		}
		if kind == collectionLeasePrefix && !committed[n] {
			lease, err := lock.OpenExclusive(collectionLeasePath(dir, n), os.O_RDWR, 0)
			if fsatomic.LockBusy(err) {
				return fmt.Errorf("%w: reader holds unreferenced generation %d", ErrCollectionCorrupt, n)
			}
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if lease != nil {
				if err := lease.Close(); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func sweepCollectionDirectory(ctx context.Context, dir string, generations []collectionGenerationState,
	result *CollectionMaintenance) error {
	if err := fsatomic.SyncDir(dir); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	committed := collectionFileReferences(generations)
	if err := checkCollectionOrphanLeases(dir, entries, committed[collectionLeasePrefix]); err != nil {
		return err
	}
	for _, e := range entries {
		if err := collectionContextError(ctx); err != nil {
			return err
		}
		kind, id, _ := collectionFileID(e.Name())
		if (kind == "" || committed[kind][id]) && !strings.HasPrefix(e.Name(), collectionPendingPrefix) {
			continue
		}
		if err := removeCollectionOrphan(filepath.Join(dir, e.Name()), result); err != nil {
			return err
		}
	}
	return fsatomic.SyncDir(dir)
}

func collectionFileReferences(generations []collectionGenerationState) map[string]map[uint64]bool {
	gens, deltas, parts := make(map[uint64]bool), make(map[uint64]bool), make(map[uint64]bool)
	for _, g := range generations {
		gens[g.ID] = true
		if g.DeltaLength > 0 {
			deltas[g.ID] = true
		}
		for _, p := range g.Parts {
			parts[p.ID] = true
		}
	}
	return map[string]map[uint64]bool{collectionLeasePrefix: gens, collectionDeltaPrefix: deltas, collectionPartPrefix: parts}
}

func removeCollectionOrphan(path string, result *CollectionMaintenance) error {
	var count int
	var size int64
	err := filepath.WalkDir(path, func(_ string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		info, err := entry.Info()
		if err == nil {
			count++
			size += info.Size()
		}
		return err
	})
	if err != nil {
		return err
	}
	if err := os.RemoveAll(path); err != nil { // #nosec G703
		return err
	}
	result.RemovedFiles += count
	result.RemovedBytes += size
	return nil
}
