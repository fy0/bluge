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
	collectionPartPrefix                 = "part-"
	collectionVecSuffix                  = ".vec"
	collectionMetaSuffix                 = ".meta"
	collectionRescoreSuffix              = ".rescore"
	collectionFlatMagic                  = "BCFL\x01\x00\x00\x00"
	collectionFlatHeader                 = 32
	collectionFlatEncodingF32     uint32 = 0
	collectionFlatEncodingSQ8     uint32 = 1
	collectionIncrementalMinBase         = 256
	collectionPartMetadataError          = "invalid part metadata row"
	collectionNativePartSizeError        = "native collection part dimensions or count mismatch"
	collectionGetVectorAction            = "get collection vector"
	collectionNativeSaveAction           = "save"
	collectionNativeReserveAction        = "reserve"
)

type collectionPartRef struct {
	ID          uint64 `json:"id"`
	Format      string `json:"format"`
	Count       uint32 `json:"count"`
	VecSize     int64  `json:"vec_size"`
	MetaSize    int64  `json:"meta_size"`
	RescoreSize int64  `json:"rescore_size,omitempty"`
}

type collectionPart struct {
	meta         *collectionPartMeta
	ownsMeta     bool
	vecMM        mmap.MMap
	vecFile      *os.File
	flatQuant    VectorQuantization
	rescoreMM    mmap.MMap
	rescoreFile  *os.File
	rescoreQuant VectorQuantization
	api          usearchNativeAPI
	handle       unsafe.Pointer
	spec         VectorSpaceSpec
}

func collectionPartVecPath(dir string, partID uint64) string {
	return filepath.Join(dir, fmt.Sprintf(collectionPartPrefix+"%020d"+collectionVecSuffix, partID))
}

func collectionPartMetaPath(dir string, partID uint64) string {
	return filepath.Join(dir, fmt.Sprintf(collectionPartPrefix+"%020d"+collectionMetaSuffix, partID))
}

func collectionPartRescorePath(dir string, partID uint64) string {
	return filepath.Join(dir, fmt.Sprintf(collectionPartPrefix+"%020d"+collectionRescoreSuffix, partID))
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
	p, err := openCollectionPartVectors(config, space, ref, false)
	if err != nil {
		if ownsMeta {
			err = errors.Join(err, meta.Close())
		}
		return nil, err
	}
	p.meta, p.ownsMeta = meta, ownsMeta
	return p, nil
}

func openCollectionPartVectors(config CollectionConfig, space collectionSpace, ref collectionPartRef,
	allowRequantization bool) (*collectionPart, error) {
	dir := collectionSpacePath(config.Path, space.Spec.ID)
	mm, file, err := mapCollectionPartFile(collectionPartVecPath(dir, ref.ID), ref.VecSize, 1)
	if err != nil {
		return nil, err
	}
	p := &collectionPart{vecMM: mm, vecFile: file, spec: space.Spec, flatQuant: space.flatQuantization()}
	if err := validateCollectionPartHeader(mm, space, ref); err != nil {
		if !allowRequantization || ref.Format != vectorBackendUSearchName || !collectionNativeMergeHeaderMatches(mm, space.Spec) {
			return nil, errors.Join(err, p.Close())
		}
	}
	if ref.Format == vectorBackendUSearchName {
		if err := p.openNative(config.LibraryPath, int(ref.Count)); err != nil {
			return nil, errors.Join(err, p.Close())
		}
	}
	if ref.RescoreSize > 0 {
		p.rescoreMM, p.rescoreFile, err = mapCollectionRescore(dir, space, ref)
		if err != nil {
			return nil, errors.Join(err, p.Close())
		}
		p.rescoreQuant = space.Spec.RescoreQuantization
	}
	return p, nil
}

func mapCollectionRescore(dir string, space collectionSpace, ref collectionPartRef) (mmap.MMap, *os.File, error) {
	mm, file, err := mapCollectionPartFile(collectionPartRescorePath(dir, ref.ID), ref.RescoreSize, collectionFlatHeader)
	if err != nil {
		return nil, nil, err
	}
	if !collectionFlatHeaderMatches(mm, space.Spec, space.Spec.RescoreQuantization, ref.Count) {
		err = fmt.Errorf("%w: invalid rescore part %d header", ErrCollectionCorrupt, ref.ID)
		return nil, nil, errors.Join(err, mm.Unmap(), file.Close())
	}
	return mm, file, nil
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
		return fmt.Errorf("%w: %s", ErrCollectionCorrupt, collectionNativePartSizeError)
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
	if p.rescoreMM != nil {
		err = errors.Join(err, p.rescoreMM.Unmap(), p.rescoreFile.Close())
		p.rescoreMM, p.rescoreFile = nil, nil
	}
	if p.ownsMeta {
		err = errors.Join(err, p.meta.Close())
	}
	p.meta = nil
	return err
}

func collectionFlatEncoding(quantization VectorQuantization) uint32 {
	if quantization == VectorQuantizationSQ8 {
		return collectionFlatEncodingSQ8
	}
	return collectionFlatEncodingF32
}

func collectionFlatStride(dims int, quantization VectorQuantization) int {
	if quantization == VectorQuantizationSQ8 {
		return flatSQ8RowStride(dims)
	}
	return dims * embeddedFloat32Bytes
}

func collectionFlatByteLen(count uint32, dims int, quantization VectorQuantization) (int, bool) {
	if count == 0 || dims <= 0 || uint64(dims) > math.MaxUint32 {
		return 0, false
	}
	stride := uint64(dims) * embeddedFloat32Bytes
	if quantization == VectorQuantizationSQ8 {
		stride = 4 + uint64(dims)
	}
	if uint64(count) > uint64(math.MaxInt)/stride {
		return 0, false
	}
	return int(uint64(count) * stride), true
}

func collectionFlatSize(count uint32, dims int, quantization VectorQuantization) (int, bool) {
	size, ok := collectionFlatByteLen(count, dims, quantization)
	if !ok || size > math.MaxInt-collectionFlatHeader {
		return 0, false
	}
	return collectionFlatHeader + size, true
}

func validateCollectionPartHeader(data []byte, space collectionSpace, ref collectionPartRef) error {
	switch ref.Format {
	case vectorBackendFlatName:
		if collectionFlatHeaderMatches(data, space.Spec, space.flatQuantization(), ref.Count) {
			return nil
		}
	case vectorBackendUSearchName:
		if usearchPayloadHeaderMatches(data, space.Spec.Dims, space.Spec.Similarity, space.Quantization) {
			return nil
		}
	}
	return fmt.Errorf("%w: invalid %s part %d header", ErrCollectionCorrupt, ref.Format, ref.ID)
}

func collectionNativeMergeHeaderMatches(data []byte, spec VectorSpaceSpec) bool {
	for _, quantization := range [...]VectorQuantization{
		VectorQuantizationF32, VectorQuantizationF16, VectorQuantizationBF16, VectorQuantizationI8,
		VectorQuantizationE5M2, VectorQuantizationB1,
	} {
		if usearchPayloadHeaderMatches(data, spec.Dims, spec.Similarity, quantization) {
			return true
		}
	}
	return false
}

func collectionFlatHeaderMatches(data []byte, spec VectorSpaceSpec, quantization VectorQuantization, count uint32) bool {
	size, ok := collectionFlatSize(count, spec.Dims, quantization)
	return ok && len(data) == size && string(data[:8]) == collectionFlatMagic &&
		binary.LittleEndian.Uint32(data[8:]) == count && binary.LittleEndian.Uint32(data[12:]) == uint32(spec.Dims) &&
		binary.LittleEndian.Uint32(data[16:]) == collectionFlatMetric(spec.Similarity) &&
		binary.LittleEndian.Uint32(data[20:]) == collectionFlatEncoding(quantization) && binary.LittleEndian.Uint32(data[28:]) == 0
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
	if ref.RescoreSize > 0 {
		rescore, rescoreFile, err := mapCollectionRescore(dir, space, ref)
		if err != nil {
			return err
		}
		defer func() { retErr = errors.Join(retErr, rescore.Unmap(), rescoreFile.Close()) }()
		if crc32.ChecksumIEEE(rescore[collectionFlatHeader:]) != binary.LittleEndian.Uint32(rescore[24:]) {
			return fmt.Errorf("%w: rescore collection part checksum mismatch", ErrCollectionCorrupt)
		}
	}
	return nil
}

func (p *collectionPart) readVector(key uint64, dst []float32) error {
	data, quantization := p.vecMM, p.flatQuant
	if p.rescoreMM != nil {
		data, quantization = p.rescoreMM, p.rescoreQuant
	} else if p.handle != nil {
		return usearchNativeStatus(p.api, p.handle, p.api.get(p.handle, key, dst), collectionGetVectorAction)
	}
	row := collectionFlatRow(data, collectionFlatStride(p.spec.Dims, quantization), key)
	if quantization == VectorQuantizationSQ8 {
		decodeFlatSQ8Row(row, dst)
	} else {
		decodeEmbeddedFlatRow(row, dst)
	}
	return nil
}

func collectionFlatRow(data []byte, stride int, key uint64) []byte {
	start := collectionFlatHeader + int(key-1)*stride
	return data[start : start+stride]
}

type collectionFlatScorer struct {
	data        []byte
	stride      int
	similarity  VectorSimilarity
	sq8         bool
	query       []float32
	queryNormSq float64
	buf         []float32
}

func newCollectionFlatScorer(data []byte, spec VectorSpaceSpec, quantization VectorQuantization, query []float32) collectionFlatScorer {
	scorer := collectionFlatScorer{data: data, stride: collectionFlatStride(spec.Dims, quantization),
		similarity: spec.Similarity, sq8: quantization == VectorQuantizationSQ8, query: query}
	if scorer.sq8 {
		scorer.queryNormSq = flatQueryNormSq(query)
	} else {
		scorer.buf = make([]float32, spec.Dims)
	}
	return scorer
}

func (s *collectionFlatScorer) score(key uint64) float64 {
	row := collectionFlatRow(s.data, s.stride, key)
	if s.sq8 {
		return vectorScoreSQ8(s.similarity, s.query, s.queryNormSq, row)
	}
	decodeEmbeddedFlatRow(row, s.buf)
	return vectorScore(s.similarity, s.query, s.buf)
}

func collectionKeyStale(stale *roaring.Bitmap, key uint64) bool {
	return stale != nil && stale.Contains(uint32(key))
}

type collectionFilterMode uint8

const (
	collectionFilterEmpty collectionFilterMode = iota
	collectionFilterAll
	collectionFilterAllowed
	collectionFilterExcluded
)

type collectionPreparedPartFilter struct {
	mode    collectionFilterMode
	corrupt bool
	keys    []uint64
}

func (p *collectionPart) prepareFilter(stale *roaring.Bitmap, candidates map[Identifier]struct{}) collectionPreparedPartFilter {
	count := p.meta.Count()
	if candidates == nil {
		return collectionUnfilteredPart(count, stale)
	}
	if len(candidates) == 0 {
		return collectionPreparedPartFilter{mode: collectionFilterEmpty}
	}
	var allowed []uint64
	if len(candidates) < count/2 {
		for id := range candidates {
			if key, _, ok := p.meta.Lookup([]byte(id)); ok && !collectionKeyStale(stale, key) {
				allowed = append(allowed, key)
			}
		}
		slices.Sort(allowed)
	} else {
		for slot := range count {
			key := uint64(slot) + 1
			if !collectionKeyStale(stale, key) {
				id, ok := p.meta.IDBytes(key)
				if !ok {
					return collectionPreparedPartFilter{corrupt: true}
				}
				if _, found := candidates[Identifier(collectionMappedString(id))]; found {
					allowed = append(allowed, key)
				}
			}
		}
	}
	switch {
	case len(allowed) == 0:
		return collectionPreparedPartFilter{mode: collectionFilterEmpty}
	case len(allowed) == count:
		return collectionPreparedPartFilter{mode: collectionFilterAll}
	case len(allowed) > count/2:
		return collectionPreparedPartFilter{mode: collectionFilterExcluded, keys: collectionComplementKeys(count, allowed)}
	default:
		return collectionPreparedPartFilter{mode: collectionFilterAllowed, keys: allowed}
	}
}

func collectionUnfilteredPart(count int, stale *roaring.Bitmap) collectionPreparedPartFilter {
	if stale == nil {
		return collectionPreparedPartFilter{mode: collectionFilterAll}
	}
	live := count - int(stale.GetCardinality())
	if live == 0 {
		return collectionPreparedPartFilter{mode: collectionFilterEmpty}
	}
	if live > count/2 {
		keys := make([]uint64, 0, count-live)
		iter := stale.Iterator()
		for iter.HasNext() {
			keys = append(keys, uint64(iter.Next()))
		}
		return collectionPreparedPartFilter{mode: collectionFilterExcluded, keys: keys}
	}
	keys := make([]uint64, 0, live)
	for slot := range count {
		if key := uint64(slot) + 1; !collectionKeyStale(stale, key) {
			keys = append(keys, key)
		}
	}
	return collectionPreparedPartFilter{mode: collectionFilterAllowed, keys: keys}
}

func collectionComplementKeys(count int, keys []uint64) []uint64 {
	other := make([]uint64, 0, count-len(keys))
	next := uint64(1)
	for _, key := range keys {
		for ; next < key; next++ {
			other = append(other, next)
		}
		next++
	}
	for ; next <= uint64(count); next++ {
		other = append(other, next)
	}
	return other
}

func (p *collectionPart) searchPrepared(query []float32, k int, plan collectionPreparedPartFilter) ([]VectorHit, error) {
	if plan.corrupt {
		return nil, fmt.Errorf("%w: %s", ErrCollectionCorrupt, collectionPartMetadataError)
	}
	count := p.meta.Count()
	var allowed, excluded []uint64
	switch plan.mode {
	case collectionFilterEmpty:
		return nil, nil
	case collectionFilterAllowed:
		allowed, count = plan.keys, len(plan.keys)
	case collectionFilterExcluded:
		excluded, count = plan.keys, count-len(plan.keys)
	}
	k = min(k, count)
	if p.handle != nil {
		return p.searchNative(query, k, count, allowed, excluded)
	}
	return p.searchFlat(query, k, allowed, excluded)
}

func (p *collectionPart) searchFlat(query []float32, k int, allowed, excluded []uint64) ([]VectorHit, error) {
	hits := make(flatVectorHitHeap, 0, k)
	scorer := newCollectionFlatScorer(p.vecMM, p.spec, p.flatQuant, query)
	score := func(key uint64) error {
		id, ok := p.meta.IDBytes(key)
		if !ok {
			return fmt.Errorf("%w: invalid flat part ID", ErrCollectionCorrupt)
		}
		hits.add(VectorHit{ID: Identifier(collectionMappedString(id)), Score: scorer.score(key)}, k)
		return nil
	}
	if allowed != nil {
		for _, key := range allowed {
			if err := score(key); err != nil {
				return nil, err
			}
		}
	} else {
		for slot := range p.meta.Count() {
			key := uint64(slot) + 1
			if len(excluded) > 0 && key == excluded[0] {
				excluded = excluded[1:]
				continue
			}
			if err := score(key); err != nil {
				return nil, err
			}
		}
	}
	return cloneCollectionHitIDs(hits), nil
}

func (p *collectionPart) searchNative(query []float32, k, count int, allowed, excluded []uint64) ([]VectorHit, error) {
	if p.rescoreMM != nil {
		return p.searchRescore(query, k, count, allowed, excluded)
	}
	for request := k + min(1, count-k); ; request += min(request, count-request) {
		keys, distances, err := searchUSearchWithKeys(p.api, p.handle, query, request, allowed, excluded)
		if err != nil {
			return nil, err
		}
		if len(keys) < request || request == count || distances[k-1] != distances[request-1] {
			return p.nativeTopHits(keys, distances, k)
		}
	}
}

func (p *collectionPart) searchRescore(query []float32, k, count int, allowed, excluded []uint64) ([]VectorHit, error) {
	oversample := p.spec.RescoreOversample
	if oversample <= 0 {
		oversample = 10
	}
	request := count
	if k <= count/oversample {
		request = min(count, max(200, k*oversample))
	}
	keys, _, err := searchUSearchWithKeys(p.api, p.handle, query, request, allowed, excluded)
	if err != nil {
		return nil, err
	}
	hits := make(flatVectorHitHeap, 0, min(len(keys), k))
	scorer := newCollectionFlatScorer(p.rescoreMM, p.spec, p.rescoreQuant, query)
	for _, key := range keys {
		id, ok := p.meta.IDBytes(key)
		if !ok {
			return nil, fmt.Errorf("%w: invalid native part key %d", ErrCollectionCorrupt, key)
		}
		hits.add(VectorHit{ID: Identifier(collectionMappedString(id)), Score: scorer.score(key)}, k)
	}
	return cloneCollectionHitIDs(hits), nil
}

func (p *collectionPart) nativeTopHits(keys []uint64, distances []float32, k int) ([]VectorHit, error) {
	hits := make(flatVectorHitHeap, 0, min(len(keys), k))
	for pos, key := range keys {
		id, ok := p.meta.IDBytes(key)
		if !ok {
			return nil, fmt.Errorf("%w: invalid native part key %d", ErrCollectionCorrupt, key)
		}
		hits.add(VectorHit{ID: Identifier(collectionMappedString(id)), Score: usearchScore(p.spec.Similarity, float64(distances[pos]))}, k)
	}
	return cloneCollectionHitIDs(hits), nil
}

func cloneCollectionHitIDs(hits flatVectorHitHeap) []VectorHit {
	for pos := range hits {
		hits[pos].ID = Identifier(strings.Clone(string(hits[pos].ID)))
	}
	return hits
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
	if collectionPartFormat(space, len(records)) == vectorBackendFlatName {
		ref.Format = vectorBackendFlatName
		ref.VecSize, err = writeCollectionFlat(vecPath, space.Spec, space.flatQuantization(), records)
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
		if err == nil && space.Spec.RescoreQuantization != "" {
			path := collectionPartRescorePath(staging, partID)
			ref.RescoreSize, err = writeCollectionFlat(path, space.Spec, space.Spec.RescoreQuantization, records)
		}
	}
	return ref, vecPath, metaPath, err
}

func collectionPartFormat(space collectionSpace, count int) string {
	if space.Storage == vectorBackendFlatName || count < space.Spec.FlatThreshold {
		return vectorBackendFlatName
	}
	return vectorBackendUSearchName
}

func writeCollectionFlat(path string, spec VectorSpaceSpec, quantization VectorQuantization, records []VectorRecord) (int64, error) {
	count := uint32(len(records))
	size, ok := collectionFlatSize(count, spec.Dims, quantization)
	if !ok {
		return 0, ErrVectorInvalidDimension
	}
	var header [collectionFlatHeader]byte
	copy(header[:], collectionFlatMagic)
	binary.LittleEndian.PutUint32(header[8:], count)
	binary.LittleEndian.PutUint32(header[12:], uint32(spec.Dims))
	binary.LittleEndian.PutUint32(header[16:], collectionFlatMetric(spec.Similarity))
	binary.LittleEndian.PutUint32(header[20:], collectionFlatEncoding(quantization))
	err := writeCollectionChecksummedFile(path, header[:], 24, func(w *bufio.Writer) error {
		row := make([]byte, collectionFlatStride(spec.Dims, quantization))
		for _, record := range records {
			if quantization == VectorQuantizationSQ8 {
				encodeFlatSQ8Row(row, record.Vector)
			} else {
				encodeEmbeddedFlatRow(row, record.Vector)
			}
			if _, err := w.Write(row); err != nil {
				return err
			}
		}
		return nil
	})
	return int64(size), err
}

func writeCollectionNative(config CollectionConfig, space collectionSpace, path string, records []VectorRecord) (int64, error) {
	if err := saveCollectionNative(config, space, path, records); err != nil {
		return 0, err
	}
	return syncCollectionFile(path)
}

func saveCollectionNative(config CollectionConfig, space collectionSpace, path string, records []VectorRecord) error {
	api, err := loadUSearchAPI(config.LibraryPath)
	if err != nil {
		return err
	}
	options := config.USearchOptions
	handle := api.create(uintptr(space.Spec.Dims), usearchMetric(space.Spec.Similarity), usearchQuantization(space.Quantization),
		uintptr(options.Connectivity), uintptr(options.ExpansionAdd), uintptr(options.ExpansionSearch))
	if handle == nil {
		return errors.New("create native collection part failed")
	}
	defer api.destroy(handle)
	if err := usearchNativeStatus(api, handle, api.reserve(handle, len(records)), collectionNativeReserveAction); err != nil {
		return err
	}
	adder := newUSearchBatchAdder(api, handle, space.Spec.Dims)
	for slot, record := range records {
		if err := adder.Add(uint64(slot)+1, record.Vector); err != nil {
			return err
		}
	}
	if err := adder.Flush(); err != nil {
		return err
	}
	return usearchNativeStatus(api, handle, api.save(handle, path), collectionNativeSaveAction)
}

func (b *collectionPartBuilder) updateCollectionNativePart(ref collectionPartRef, meta *collectionPartMeta,
	stale *roaring.Bitmap, additions []VectorRecord) (bool, error) {
	if b.space.Spec.RescoreQuantization != "" {
		return false, nil
	}
	live := collectionPartLiveCount(ref, stale)
	finalCount := live + len(additions)
	if ref.Format != vectorBackendUSearchName || collectionPartFormat(b.space, finalCount) != vectorBackendUSearchName ||
		live < collectionIncrementalMinBase || int(ref.Count)-live > int(ref.Count)/5 || uint64(finalCount) > math.MaxUint32 {
		return false, nil
	}
	source := collectionPartVecPath(b.dir, ref.ID)
	matches, err := b.nativePartMatchesOptions(source, ref, finalCount)
	if err != nil || !matches {
		return false, err
	}
	if b.next == math.MaxUint64 {
		return false, errCollectionIDOverflow
	}
	target, metaPath := collectionPartVecPath(b.staging, b.next), collectionPartMetaPath(b.staging, b.next)
	entries, err := b.saveNativePartUpdate(source, target, meta, stale, additions, finalCount)
	if err != nil {
		return false, err
	}
	newRef := collectionPartRef{ID: b.next, Format: ref.Format, Count: uint32(finalCount)}
	newRef.VecSize, err = syncCollectionFile(target)
	if err != nil {
		return false, err
	}
	newRef.MetaSize, err = writeCollectionPartMeta(metaPath, entries)
	if err != nil {
		return false, err
	}
	return true, b.publishPart(newRef, target, metaPath)
}

func (b *collectionPartBuilder) nativePartMatchesOptions(path string, ref collectionPartRef, finalCount int) (bool, error) {
	mm, file, err := mapCollectionPartFile(path, ref.VecSize, 1)
	if err != nil {
		return false, err
	}
	options := b.config.USearchOptions
	options.Quantization = b.space.Quantization
	matches := usearchPayloadMatchesOptions(mm, b.space.Spec.Dims, b.space.Spec.Similarity, options)
	if matches {
		present, deleted, ok := usearchPayloadDeadSlots(mm)
		total := present + deleted
		matches = ok && present == uint64(ref.Count) &&
			(uint64(finalCount) >= total || total-uint64(finalCount) <= total/5)
	}
	return matches, errors.Join(mm.Unmap(), file.Close())
}

func (b *collectionPartBuilder) saveNativePartUpdate(source, target string, meta *collectionPartMeta,
	stale *roaring.Bitmap, additions []VectorRecord, finalCount int) ([]collectionMetaEntry, error) {
	api, err := loadUSearchAPI(b.config.LibraryPath)
	if err != nil {
		return nil, err
	}
	handle := api.open(source)
	if handle == nil {
		return nil, fmt.Errorf("%w: open mutable native collection part failed", ErrCollectionCorrupt)
	}
	defer api.destroy(handle)
	dims := b.space.Spec.Dims
	if api.dimensions(handle) != dims || api.size(handle) != meta.Count() {
		return nil, fmt.Errorf("%w: %s", ErrCollectionCorrupt, collectionNativePartSizeError)
	}
	slots, err := prepareCollectionNativeSlots(api, handle, meta, stale, finalCount, dims)
	if err != nil {
		return nil, err
	}
	if err := slots.insert(api, handle, dims, additions); err != nil {
		return nil, err
	}
	return slots.entries, usearchNativeStatus(api, handle, api.save(handle, target), collectionNativeSaveAction)
}

type collectionNativeSlots struct {
	entries  []collectionMetaEntry
	holes    []uint64
	overflow []VectorRecord
	nextKey  uint64
}

func prepareCollectionNativeSlots(api usearchNativeAPI, handle unsafe.Pointer, meta *collectionPartMeta,
	stale *roaring.Bitmap, finalCount, dims int) (collectionNativeSlots, error) {
	slots := collectionNativeSlots{entries: make([]collectionMetaEntry, finalCount), nextKey: uint64(meta.Count()) + 1}
	var remove []uint64
	for slot := range meta.Count() {
		key := uint64(slot) + 1
		if collectionKeyStale(stale, key) {
			remove = append(remove, key)
			if slot < finalCount {
				slots.holes = append(slots.holes, key)
			}
			continue
		}
		entry, err := collectionMetaEntryAt(meta, key)
		if err != nil {
			return slots, err
		}
		if slot < finalCount {
			slots.entries[slot] = entry
			continue
		}
		vector := make([]float32, dims)
		if err := usearchNativeStatus(api, handle, api.get(handle, key, vector), collectionGetVectorAction); err != nil {
			return slots, err
		}
		slots.overflow = append(slots.overflow, VectorRecord{ID: entry.ID, Revision: entry.Revision, Vector: vector})
		remove = append(remove, key)
	}
	if len(remove) != 0 {
		if err := usearchNativeStatus(api, handle, api.removeBatch(handle, remove), "remove collection batch"); err != nil {
			return slots, err
		}
		return slots, usearchNativeStatus(api, handle, api.compact(handle), usearchCompactAction)
	}
	return slots, nil
}

func collectionMetaEntryAt(meta *collectionPartMeta, key uint64) (collectionMetaEntry, error) {
	id, idOK := meta.IDBytes(key)
	revision, revOK := meta.RevBytes(key)
	if !idOK || !revOK {
		return collectionMetaEntry{}, fmt.Errorf("%w: %s", ErrCollectionCorrupt, collectionPartMetadataError)
	}
	return collectionMetaEntry{ID: Identifier(collectionMappedString(id)), Revision: collectionMappedString(revision)}, nil
}

func (s *collectionNativeSlots) insert(api usearchNativeAPI, handle unsafe.Pointer, dims int, additions []VectorRecord) error {
	if err := usearchNativeStatus(api, handle, api.reserve(handle, len(s.entries)), collectionNativeReserveAction); err != nil {
		return err
	}
	adder := newUSearchBatchAdder(api, handle, dims)
	for _, records := range [...][]VectorRecord{s.overflow, additions} {
		for _, record := range records {
			var key uint64
			if len(s.holes) != 0 {
				key, s.holes = s.holes[0], s.holes[1:]
			} else {
				key = s.nextKey
				s.nextKey++
			}
			if err := adder.Add(key, record.Vector); err != nil {
				return err
			}
			s.entries[key-1] = collectionMetaEntry{ID: record.ID, Revision: record.Revision}
		}
	}
	return adder.Flush()
}
