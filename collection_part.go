package bluge

import (
	"bufio"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unsafe"

	"github.com/RoaringBitmap/roaring/v2"
	"github.com/blevesearch/mmap-go"
)

const (
	collectionPartPrefix = "part-"
	collectionVecSuffix  = ".vec"
	collectionMetaSuffix = ".meta"
	collectionFlatMagic  = "BCFL\x01\x00\x00\x00"
	collectionFlatHeader = 32
)

type collectionPartRef struct {
	ID       uint64 `json:"id"`
	Format   string `json:"format"`
	Count    uint32 `json:"count"`
	VecSize  int64  `json:"vec_size"`
	MetaSize int64  `json:"meta_size"`
}

type collectionPart struct {
	meta     *collectionPartMeta
	ownsMeta bool
	vecMM    mmap.MMap
	vecFile  *os.File
	api      usearchNativeAPI
	handle   unsafe.Pointer
	spec     VectorSpaceSpec
}

func collectionPartVecPath(dir string, partID uint64) string {
	return filepath.Join(dir, fmt.Sprintf(collectionPartPrefix+"%020d"+collectionVecSuffix, partID))
}

func collectionPartMetaPath(dir string, partID uint64) string {
	return filepath.Join(dir, fmt.Sprintf(collectionPartPrefix+"%020d"+collectionMetaSuffix, partID))
}

func openCollectionPart(config CollectionConfig, space collectionSpace, ref collectionPartRef,
	meta *collectionPartMeta) (*collectionPart, error) {
	ownsMeta := meta == nil
	if ownsMeta {
		dir := collectionSpacePath(config.Path, space.Spec.ID)
		var err error
		meta, err = openCollectionPartMeta(collectionPartMetaPath(dir, ref.ID), ref.Count, ref.MetaSize)
		if err != nil {
			return nil, err
		}
	}
	p, err := openCollectionPartVectors(config, space, ref)
	if err != nil {
		if ownsMeta {
			err = errors.Join(err, meta.Close())
		}
		return nil, err
	}
	p.meta, p.ownsMeta = meta, ownsMeta
	return p, nil
}

func openCollectionPartVectors(config CollectionConfig, space collectionSpace, ref collectionPartRef) (*collectionPart, error) {
	dir := collectionSpacePath(config.Path, space.Spec.ID)
	mm, file, err := mapCollectionPartFile(collectionPartVecPath(dir, ref.ID), ref.VecSize, 1)
	if err != nil {
		return nil, err
	}
	p := &collectionPart{vecMM: mm, vecFile: file, spec: space.Spec}
	if err := validateCollectionPartHeader(mm, space, ref); err != nil {
		return nil, errors.Join(err, p.Close())
	}
	if ref.Format == vectorBackendUSearchName {
		if err := p.openNative(config.LibraryPath, int(ref.Count)); err != nil {
			return nil, errors.Join(err, p.Close())
		}
	}
	return p, nil
}

func (p *collectionPart) openNative(libraryPath string, count int) error {
	api, err := loadUSearchAPI(libraryPath)
	if err != nil {
		return err
	}
	p.api, p.handle = api, api.viewBuffer(p.vecMM)
	if p.handle == nil {
		return fmt.Errorf("%w: view native collection part failed", ErrCollectionCorrupt)
	}
	if api.dimensions(p.handle) != p.spec.Dims || api.size(p.handle) != count {
		return fmt.Errorf("%w: native collection part dimensions or count mismatch", ErrCollectionCorrupt)
	}
	return nil
}

func (p *collectionPart) Close() error {
	if p.vecFile == nil {
		return nil
	}
	if p.handle != nil {
		p.api.destroy(p.handle)
		p.handle = nil
	}
	err := p.vecMM.Unmap()
	err = errors.Join(err, p.vecFile.Close())
	p.vecMM, p.vecFile = nil, nil
	if p.ownsMeta {
		err = errors.Join(err, p.meta.Close())
	}
	p.meta = nil
	return err
}

func collectionFlatSize(count uint32, dims int) (int, bool) {
	if count == 0 || dims <= 0 || uint64(dims) > math.MaxUint32 {
		return 0, false
	}
	size, err := embeddedFlatByteLen(int(count), uint32(dims))
	if err != nil || size > math.MaxInt-collectionFlatHeader {
		return 0, false
	}
	return collectionFlatHeader + size, true
}

func validateCollectionPartHeader(data []byte, space collectionSpace, ref collectionPartRef) error {
	switch ref.Format {
	case vectorBackendFlatName:
		if collectionFlatHeaderMatches(data, space.Spec, ref.Count) {
			return nil
		}
	case vectorBackendUSearchName:
		if usearchPayloadHeaderMatches(data, space.Spec.Dims, space.Spec.Similarity, space.Quantization) {
			return nil
		}
	}
	return fmt.Errorf("%w: invalid %s part %d header", ErrCollectionCorrupt, ref.Format, ref.ID)
}

func collectionFlatHeaderMatches(data []byte, spec VectorSpaceSpec, count uint32) bool {
	size, ok := collectionFlatSize(count, spec.Dims)
	return ok && len(data) == size && string(data[:8]) == collectionFlatMagic &&
		binary.LittleEndian.Uint32(data[8:]) == count && binary.LittleEndian.Uint32(data[12:]) == uint32(spec.Dims) &&
		binary.LittleEndian.Uint32(data[16:]) == collectionFlatMetric(spec.Similarity) &&
		binary.LittleEndian.Uint32(data[20:]) == 0 && binary.LittleEndian.Uint32(data[28:]) == 0
}

func collectionFlatMetric(similarity VectorSimilarity) uint32 {
	switch similarity {
	case VectorCosine:
		return 1
	case VectorDot:
		return 2
	case VectorL2:
		return 3
	default:
		return 0
	}
}

func verifyCollectionPart(dir string, space collectionSpace, ref collectionPartRef) (retErr error) {
	if err := verifyCollectionPartMeta(collectionPartMetaPath(dir, ref.ID), ref.Count, ref.MetaSize); err != nil {
		return err
	}
	mm, file, err := mapCollectionPartFile(collectionPartVecPath(dir, ref.ID), ref.VecSize, 1)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, mm.Unmap(), file.Close()) }()
	if err := validateCollectionPartHeader(mm, space, ref); err != nil {
		return err
	}
	if ref.Format == vectorBackendFlatName && crc32.ChecksumIEEE(mm[collectionFlatHeader:]) != binary.LittleEndian.Uint32(mm[24:]) {
		return fmt.Errorf("%w: flat collection part checksum mismatch", ErrCollectionCorrupt)
	}
	return nil
}

func (p *collectionPart) readVector(key uint64, dst []float32) error {
	if p.handle != nil {
		return usearchNativeStatus(p.api, p.handle, p.api.get(p.handle, key, dst), "get collection vector")
	}
	stride := p.spec.Dims * embeddedFloat32Bytes
	start := collectionFlatHeader + int(key-1)*stride
	decodeEmbeddedFlatRow(p.vecMM[start:start+stride], dst)
	return nil
}

func (p *collectionPart) search(query []float32, k int, stale *roaring.Bitmap,
	candidates map[Identifier]struct{}) ([]VectorHit, error) {
	k = min(k, p.meta.Count())
	if p.handle != nil {
		return p.searchNative(query, k, stale, candidates)
	}
	return p.searchFlat(query, k, stale, candidates)
}

func collectionKeyStale(stale *roaring.Bitmap, key uint64) bool {
	return stale != nil && stale.Contains(uint32(key))
}

func (p *collectionPart) searchFlat(query []float32, k int, stale *roaring.Bitmap,
	candidates map[Identifier]struct{}) ([]VectorHit, error) {
	hits := make(flatVectorHitHeap, 0, k)
	buf := make([]float32, p.spec.Dims)
	score := func(key uint64) error {
		if collectionKeyStale(stale, key) {
			return nil
		}
		id, ok := p.meta.IDBytes(key)
		if !ok {
			return fmt.Errorf("%w: invalid flat part ID", ErrCollectionCorrupt)
		}
		if _, found := candidates[Identifier(id)]; candidates != nil && !found {
			return nil
		}
		if err := p.readVector(key, buf); err != nil {
			return err
		}
		hits.add(VectorHit{ID: Identifier(collectionMappedString(id)), Score: vectorScore(p.spec.Similarity, query, buf)}, k)
		return nil
	}
	if candidates != nil && len(candidates) < p.meta.Count()/2 {
		for id := range candidates {
			if key, _, ok := p.meta.Lookup([]byte(id)); ok {
				if err := score(key); err != nil {
					return nil, err
				}
			}
		}
	} else {
		for slot := range p.meta.Count() {
			if err := score(uint64(slot) + 1); err != nil {
				return nil, err
			}
		}
	}
	for pos := range hits {
		hits[pos].ID = Identifier(strings.Clone(string(hits[pos].ID)))
	}
	return hits, nil
}

func (p *collectionPart) searchNative(query []float32, k int, stale *roaring.Bitmap,
	candidates map[Identifier]struct{}) ([]VectorHit, error) {
	allowed, excluded := p.nativeKeys(stale, candidates)
	if allowed != nil {
		k = min(k, len(allowed))
	}
	if k == 0 {
		return []VectorHit{}, nil
	}
	keys, distances, err := searchUSearchWithKeys(p.api, p.handle, query, k, allowed, excluded)
	if err != nil {
		return nil, err
	}
	hits := make([]VectorHit, len(keys))
	for pos, key := range keys {
		id, ok := p.meta.IDBytes(key)
		if !ok {
			return nil, fmt.Errorf("%w: invalid native part key %d", ErrCollectionCorrupt, key)
		}
		hits[pos] = VectorHit{ID: Identifier(id), Score: usearchScore(p.spec.Similarity, float64(distances[pos]))}
	}
	return hits, nil
}

func (p *collectionPart) nativeKeys(stale *roaring.Bitmap, candidates map[Identifier]struct{}) (allowed, excluded []uint64) {
	if candidates != nil {
		allowed = make([]uint64, 0, min(len(candidates), p.meta.Count()))
		for id := range candidates {
			if key, _, ok := p.meta.Lookup([]byte(id)); ok && !collectionKeyStale(stale, key) {
				allowed = append(allowed, key)
			}
		}
		slices.Sort(allowed)
		return allowed, nil
	}
	if stale == nil {
		return nil, nil
	}
	if stale.GetCardinality() < uint64(p.meta.Count())/2 {
		excluded = make([]uint64, 0, stale.GetCardinality())
		iter := stale.Iterator()
		for iter.HasNext() {
			excluded = append(excluded, uint64(iter.Next()))
		}
		return nil, excluded
	}
	allowed = make([]uint64, 0, p.meta.Count()-int(stale.GetCardinality()))
	for slot := range p.meta.Count() {
		if key := uint64(slot) + 1; !collectionKeyStale(stale, key) {
			allowed = append(allowed, key)
		}
	}
	return allowed, nil
}

func buildCollectionPart(config CollectionConfig, space collectionSpace, staging string, partID uint64,
	records []VectorRecord) (collectionPartRef, string, string, error) {
	ref := collectionPartRef{ID: partID, Format: vectorBackendUSearchName}
	if len(records) == 0 || uint64(len(records)) > math.MaxUint32 {
		return ref, "", "", errors.New("invalid collection part vector count")
	}
	ref.Count = uint32(len(records))
	slices.SortFunc(records, func(left, right VectorRecord) int { return cmp.Compare(left.ID, right.ID) })
	vecPath, metaPath := collectionPartVecPath(staging, partID), collectionPartMetaPath(staging, partID)
	entries := make([]collectionMetaEntry, len(records))
	for slot, record := range records {
		entries[slot] = collectionMetaEntry{ID: record.ID, Revision: record.Revision}
	}
	var err error
	ref.MetaSize, err = writeCollectionPartMeta(metaPath, entries)
	if err != nil {
		return ref, "", "", err
	}
	if space.Storage == vectorBackendFlatName || len(records) < space.Spec.FlatThreshold {
		ref.Format = vectorBackendFlatName
		ref.VecSize, err = writeCollectionFlat(vecPath, space.Spec, records)
	} else {
		file, createErr := os.CreateTemp(staging, usearchTempPattern+collectionVecSuffix) // #nosec G703
		if createErr != nil {
			return ref, "", "", createErr
		}
		vecPath = file.Name()
		if err := file.Close(); err != nil {
			return ref, "", "", err
		}
		ref.VecSize, err = writeCollectionNative(config, space, vecPath, records)
	}
	return ref, vecPath, metaPath, err
}

func writeCollectionFlat(path string, spec VectorSpaceSpec, records []VectorRecord) (int64, error) {
	count := uint32(len(records))
	size, ok := collectionFlatSize(count, spec.Dims)
	if !ok {
		return 0, ErrVectorInvalidDimension
	}
	var header [collectionFlatHeader]byte
	copy(header[:], collectionFlatMagic)
	binary.LittleEndian.PutUint32(header[8:], count)
	binary.LittleEndian.PutUint32(header[12:], uint32(spec.Dims))
	binary.LittleEndian.PutUint32(header[16:], collectionFlatMetric(spec.Similarity))
	err := writeCollectionChecksummedFile(path, header[:], 24, func(w *bufio.Writer) error {
		row := make([]byte, spec.Dims*embeddedFloat32Bytes)
		for _, record := range records {
			encodeEmbeddedFlatRow(row, record.Vector)
			if _, err := w.Write(row); err != nil {
				return err
			}
		}
		return nil
	})
	return int64(size), err
}

func writeCollectionNative(config CollectionConfig, space collectionSpace, path string, records []VectorRecord) (int64, error) {
	api, err := loadUSearchAPI(config.LibraryPath)
	if err != nil {
		return 0, err
	}
	options := config.USearchOptions
	handle := api.create(uintptr(space.Spec.Dims), usearchMetric(space.Spec.Similarity), usearchQuantization(space.Quantization),
		uintptr(options.Connectivity), uintptr(options.ExpansionAdd), uintptr(options.ExpansionSearch))
	if handle == nil {
		return 0, errors.New("create native collection part failed")
	}
	defer api.destroy(handle)
	if err := usearchNativeStatus(api, handle, api.reserve(handle, len(records)), "reserve"); err != nil {
		return 0, err
	}
	adder := newUSearchBatchAdder(api, handle, space.Spec.Dims)
	for slot, record := range records {
		if err := adder.Add(uint64(slot)+1, record.Vector); err != nil {
			return 0, err
		}
	}
	if err := adder.Flush(); err != nil {
		return 0, err
	}
	if err := usearchNativeStatus(api, handle, api.save(handle, path), "save"); err != nil {
		return 0, err
	}
	return syncCollectionFile(path)
}
