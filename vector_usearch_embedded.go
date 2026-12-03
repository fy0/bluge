package bluge

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"runtime"
	"slices"
	"sort"
	"sync"
	"unsafe"

	"github.com/RoaringBitmap/roaring/v2"

	"github.com/fy0/bluge/index"
	"github.com/fy0/bluge/index/mergeplan"
	zapxtext "github.com/fy0/bluge/internal/zapxtext"
	segment "github.com/fy0/bluge/segment"
)

// DefaultEmbeddedFlatThreshold is the recommended size below which segments use exact search.
const DefaultEmbeddedFlatThreshold = 2048

type EmbeddedUSearchVectorBackend struct {
	libraryPath   string
	options       USearchVectorOptions
	flatThreshold int
}

func NewEmbeddedUSearchVectorBackend() *EmbeddedUSearchVectorBackend {
	return &EmbeddedUSearchVectorBackend{options: defaultUSearchVectorOptions()}
}

func (b *EmbeddedUSearchVectorBackend) Name() string { return vectorBackendUSearchName }

func (b *EmbeddedUSearchVectorBackend) WithLibraryPath(path string) *EmbeddedUSearchVectorBackend {
	copy := *b
	copy.libraryPath = path
	return &copy
}

func (b *EmbeddedUSearchVectorBackend) HardwareAcceleration() (USearchHardwareInfo, error) {
	api, err := loadUSearchAPI(b.libraryPath)
	if err != nil {
		return USearchHardwareInfo{}, err
	}
	probe := api.(usearchHardwareAPI)
	return USearchHardwareInfo{
		Compiled:  probe.hardwareAccelerationCompiled(),
		Available: probe.hardwareAccelerationAvailable(),
	}, nil
}

// WithOptions returns a copy configured to build and merge new vector payloads with options.
func (b *EmbeddedUSearchVectorBackend) WithOptions(options USearchVectorOptions) *EmbeddedUSearchVectorBackend {
	copy := *b
	copy.options = options
	return &copy
}

// WithFlatThreshold returns a copy with an exclusive size threshold for exact Flat payloads.
// Zero builds only HNSW payloads. SQ8 requires math.MaxInt and always builds Flat payloads.
func (b *EmbeddedUSearchVectorBackend) WithFlatThreshold(vectors int) *EmbeddedUSearchVectorBackend {
	copy := *b
	copy.flatThreshold = vectors
	return &copy
}

// DefaultEmbeddedVectorMergePlanOptions returns the recommended merge settings for embedded vectors.
func DefaultEmbeddedVectorMergePlanOptions() mergeplan.Options {
	return mergeplan.Options{
		MaxSegmentsPerTier:   4,
		MaxSegmentSize:       5000000,
		TierGrowth:           10.0,
		SegmentsPerMergeTask: 4,
		FloorSegmentSize:     DefaultEmbeddedFlatThreshold,
		ReclaimDeletesWeight: 2.5,
	}
}

func (b *EmbeddedUSearchVectorBackend) validateFlatThreshold() error {
	if b.options.Quantization == VectorQuantizationSQ8 && b.flatThreshold != math.MaxInt {
		return errors.New("embedded sq8 requires flat threshold math.MaxInt; usearch HNSW does not support sq8")
	}
	if b.flatThreshold < 0 {
		return fmt.Errorf("embedded vector flat threshold must be non-negative: %d", b.flatThreshold)
	}
	return nil
}

func (b *EmbeddedUSearchVectorBackend) Open(Config) (VectorIndex, error) {
	return nil, errors.New("embedded usearch backend is opened from an index snapshot")
}

func (b *EmbeddedUSearchVectorBackend) BuildVectorPayload(field string,
	records []segment.VectorRecord) (segment.VectorPayload, error) {
	if err := b.validateFlatThreshold(); err != nil {
		return segment.VectorPayload{}, err
	}
	if len(records) == 0 {
		return segment.VectorPayload{}, nil
	}
	if len(records) < b.flatThreshold || b.options.Quantization == VectorQuantizationSQ8 {
		return buildEmbeddedFlatPayload(records, b.flatBackendName())
	}
	return b.buildEmbeddedHNSWPayload(field, records)
}

func (b *EmbeddedUSearchVectorBackend) buildEmbeddedHNSWPayload(field string,
	records []segment.VectorRecord) (segment.VectorPayload, error) {
	options, err := b.options.normalized()
	if err != nil {
		return segment.VectorPayload{}, err
	}
	dimensions := len(records[0].Values)
	similarity := VectorSimilarity(records[0].Similarity)
	if !validUSearchQuantizationForSimilarity(options.Quantization, similarity) {
		return segment.VectorPayload{}, fmt.Errorf("usearch quantization %q does not support similarity %q", options.Quantization, similarity)
	}
	api, err := loadUSearchAPI(b.libraryPath)
	if err != nil {
		return segment.VectorPayload{}, err
	}
	handle := api.create(uintptr(dimensions), usearchMetric(similarity), usearchQuantization(options.Quantization),
		uintptr(options.Connectivity), uintptr(options.ExpansionAdd), uintptr(options.ExpansionSearch))
	if handle == nil {
		return segment.VectorPayload{}, fmt.Errorf("create embedded usearch field %q failed", field)
	}
	defer api.destroy(handle)
	if status := api.reserve(handle, len(records)); status != 0 {
		return segment.VectorPayload{}, usearchNativeStatus(api, handle, status, "reserve")
	}
	adder := newUSearchBatchAdder(api, handle, dimensions)
	for key := range uint64(len(records)) {
		if err := adder.Add(key+1, records[key].Values); err != nil {
			return segment.VectorPayload{}, err
		}
	}
	if err := adder.Flush(); err != nil {
		return segment.VectorPayload{}, err
	}
	data, err := serializeUSearchIndex(api, handle)
	if err != nil {
		return segment.VectorPayload{}, fmt.Errorf("serialize embedded usearch field %q: %w", field, err)
	}
	docIDs := make([]uint32, len(records))
	for i, record := range records {
		docIDs[i] = record.DocNum
	}
	return segment.VectorPayload{
		Backend:    b.Name(),
		Dimensions: uint32(dimensions),
		Similarity: string(similarity),
		DocIDs:     docIDs,
		Data:       data,
	}, nil
}

func serializeUSearchIndex(api usearchNativeAPI, handle unsafe.Pointer) ([]byte, error) {
	length := api.serializedLength(handle)
	if length <= 0 {
		return nil, errors.New("native index has no serialized bytes")
	}
	data := make([]byte, length)
	if status := api.saveBuffer(handle, data); status != 0 {
		return nil, usearchNativeStatus(api, handle, status, "save buffer")
	}
	return data, nil
}

type embeddedUSearchVectorIndex struct {
	mu       sync.RWMutex
	snapshot *index.Snapshot
	fields   map[string][]embeddedUSearchSegment
	closed   bool
}

type embeddedUSearchSegment struct {
	api           usearchNativeAPI
	handle        unsafe.Pointer
	payload       segment.VectorPayload
	offset        uint64
	documentCount uint64
	deleted       *roaring.Bitmap
	docOrder      []embeddedDocKey
}

type vectorSegmentUnwrapper interface {
	UnderlyingSegment() segment.Segment
}

type vectorPayloadReader interface {
	VectorPayload(string) (segment.VectorPayload, error)
}

type snapshotSegmentAccess interface {
	Segment() segment.Segment
	Deleted() *roaring.Bitmap
}

func visitVectorPayloads(snapshot *index.Snapshot,
	visit func(segment.Segment, *roaring.Bitmap, uint64, string, segment.VectorPayload) error) error {
	var offset uint64
	for _, candidate := range snapshot.Segments() {
		access := candidate.(snapshotSegmentAccess)
		inner := access.Segment()
		if unwrap, ok := inner.(vectorSegmentUnwrapper); ok {
			inner = unwrap.UnderlyingSegment()
		}
		reader, ok := inner.(vectorPayloadReader)
		if ok {
			for _, field := range inner.Fields() {
				payload, err := reader.VectorPayload(field)
				if errors.Is(err, zapxtext.ErrVectorPayloadNotFound) {
					continue
				}
				if err != nil {
					return err
				}
				if err := visit(inner, access.Deleted(), offset, field, payload); err != nil {
					return err
				}
			}
		}
		offset += inner.Count()
	}
	return nil
}

func (b *EmbeddedUSearchVectorBackend) VectorFieldSpecs(snapshot *index.Snapshot) (map[string]VectorFieldSpec, error) {
	fields := make(map[string]VectorFieldSpec)
	err := visitVectorPayloads(snapshot,
		func(_ segment.Segment, _ *roaring.Bitmap, _ uint64, field string, payload segment.VectorPayload) error {
			spec := VectorFieldSpec{Name: field, Dims: int(payload.Dimensions), Similarity: VectorSimilarity(payload.Similarity)}
			if previous, exists := fields[field]; exists && previous != spec {
				return fmt.Errorf("inconsistent vector field %q", field)
			}
			fields[field] = spec
			return nil
		})
	return fields, err
}

func (b *EmbeddedUSearchVectorBackend) OpenSnapshot(snapshot *index.Snapshot) (VectorIndex, error) {
	var api usearchNativeAPI
	rv := &embeddedUSearchVectorIndex{snapshot: snapshot, fields: make(map[string][]embeddedUSearchSegment)}
	err := visitVectorPayloads(snapshot,
		func(inner segment.Segment, deleted *roaring.Bitmap, offset uint64, field string, payload segment.VectorPayload) error {
			handle, err := b.openEmbeddedPayload(&api, field, payload)
			if err != nil {
				return err
			}
			rv.fields[field] = append(rv.fields[field], embeddedUSearchSegment{
				api: api, handle: handle, payload: payload, offset: offset,
				documentCount: inner.Count(), deleted: deleted, docOrder: embeddedDocOrder(payload.DocIDs),
			})
			return nil
		})
	if err != nil {
		_ = rv.Close()
		return nil, err
	}
	return rv, nil
}

func (b *EmbeddedUSearchVectorBackend) openEmbeddedPayload(api *usearchNativeAPI, field string,
	payload segment.VectorPayload) (unsafe.Pointer, error) {
	switch payload.Backend {
	case embeddedFlatBackendName, embeddedFlatSQ8BackendName:
		return nil, validateEmbeddedFlatPayload(payload)
	case vectorBackendUSearchName:
		if *api == nil {
			loaded, err := loadUSearchAPI(b.libraryPath)
			if err != nil {
				return nil, fmt.Errorf("%w: %v", ErrVectorUnsupported, err)
			}
			*api = loaded
		}
		handle := (*api).viewBuffer(payload.Data)
		if handle == nil {
			return nil, fmt.Errorf("open embedded vector field %q failed", field)
		}
		return handle, nil
	default:
		return nil, fmt.Errorf("unsupported embedded vector backend %q", payload.Backend)
	}
}

func (e *embeddedUSearchVectorIndex) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil
	}
	e.closed = true
	for field, segments := range e.fields {
		for _, segment := range segments {
			if segment.handle != nil {
				segment.api.destroy(segment.handle)
				runtime.KeepAlive(segment.payload.Data)
			}
		}
		delete(e.fields, field)
	}
	return nil
}

func (e *embeddedUSearchVectorIndex) Search(field string, query []float32, k int,
	filter Query) ([]VectorHit, error) {
	if filter != nil {
		return nil, ErrVectorFilterUnsupported
	}
	return e.SearchCandidates(field, query, k, nil)
}

func (e *embeddedUSearchVectorIndex) SearchCandidates(field string, query []float32,
	k int, allowed map[Identifier]struct{}) ([]VectorHit, error) {
	if err := validateVectorQuery(query, k); err != nil {
		return nil, err
	}
	return e.searchVectorCandidates(field, query, k, allowed)
}

func (e *embeddedUSearchVectorIndex) searchVectorCandidates(field string, query []float32,
	k int, allowed map[Identifier]struct{}) ([]VectorHit, error) {
	return e.searchCandidates(field, query, k, allowed, nil)
}

func (e *embeddedUSearchVectorIndex) searchDocumentCandidates(field string, query []float32,
	k int, allowed []uint64) ([]VectorHit, error) {
	return e.searchCandidates(field, query, k, nil, allowed)
}

// Stored IDs are resolved only for filtering and candidates that can survive ranking.
type embeddedVectorCandidate struct {
	globalDoc uint64
	score     float64
	id        Identifier
	idSet     bool
}

func (e *embeddedUSearchVectorIndex) searchCandidates(field string, query []float32,
	k int, allowedIDs map[Identifier]struct{}, allowedDocs []uint64) ([]VectorHit, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.closed {
		return nil, errors.New("embedded usearch vector index is closed")
	}
	segments := e.fields[field]
	if len(segments) == 0 {
		return nil, fmt.Errorf("%w: %q", ErrVectorFieldNotFound, field)
	}
	if int(segments[0].payload.Dimensions) != len(query) {
		return nil, fmt.Errorf("%w: field %q", ErrVectorInvalidDimension, field)
	}
	if k <= 0 || (allowedIDs != nil && len(allowedIDs) == 0) ||
		(allowedDocs != nil && len(allowedDocs) == 0) {
		return []VectorHit{}, nil
	}
	candidates, err := e.collectCandidates(segments, query, k, allowedIDs, allowedDocs)
	if err != nil {
		return nil, err
	}
	return e.rankCandidates(candidates, k)
}

// Ties use IDs; candidates below the score cutoff need no identifier reads.
func (e *embeddedUSearchVectorIndex) rankCandidates(candidates []embeddedVectorCandidate,
	k int) ([]VectorHit, error) {
	if len(candidates) <= k {
		if err := e.resolveCandidateIDs(candidates); err != nil {
			return nil, err
		}
		slices.SortFunc(candidates, compareScoreThenID)
		return vectorHits(candidates), nil
	}
	slices.SortFunc(candidates, func(a, b embeddedVectorCandidate) int {
		return cmp.Compare(b.score, a.score)
	})
	cutoff := candidates[k-1].score
	above := sort.Search(len(candidates), func(i int) bool {
		return candidates[i].score <= cutoff
	})
	tiedEnd := above + sort.Search(len(candidates)-above, func(i int) bool {
		return candidates[above+i].score < cutoff
	})
	if err := e.resolveCandidateIDs(candidates[:tiedEnd]); err != nil {
		return nil, err
	}
	selected, tied := candidates[:above], candidates[above:tiedEnd]
	slices.SortFunc(selected, compareScoreThenID)
	slices.SortFunc(tied, func(a, b embeddedVectorCandidate) int {
		return cmp.Compare(a.id, b.id)
	})
	return vectorHits(candidates[:k]), nil
}

func compareScoreThenID(a, b embeddedVectorCandidate) int {
	if byScore := cmp.Compare(b.score, a.score); byScore != 0 {
		return byScore
	}
	return cmp.Compare(a.id, b.id)
}

func vectorHits(candidates []embeddedVectorCandidate) []VectorHit {
	hits := make([]VectorHit, len(candidates))
	for pos, candidate := range candidates {
		hits[pos] = VectorHit{ID: candidate.id, Score: candidate.score, Number: candidate.globalDoc, HasNumber: true}
	}
	return hits
}

func (e *embeddedUSearchVectorIndex) resolveCandidateIDs(
	candidates []embeddedVectorCandidate) error {
	var numbers []uint64
	for _, candidate := range candidates {
		if !candidate.idSet {
			numbers = append(numbers, candidate.globalDoc)
		}
	}
	ids, err := e.documentIDs(numbers)
	if err != nil {
		return err
	}
	pos := 0
	for i := range candidates {
		if !candidates[i].idSet {
			candidates[i].id = Identifier(ids[pos])
			candidates[i].idSet = true
			pos++
		}
	}
	return nil
}

func (e *embeddedUSearchVectorIndex) documentIDs(numbers []uint64) ([]string, error) {
	for range numbers {
		recordVectorStoredIDRead()
	}
	return e.snapshot.DocumentIDs(numbers)
}

var _ VectorBackend = (*EmbeddedUSearchVectorBackend)(nil)
var _ segment.VectorSegmentBackend = (*EmbeddedUSearchVectorBackend)(nil)
var _ VectorCandidateSearcher = (*embeddedUSearchVectorIndex)(nil)
var _ vectorDocumentCandidateSearcher = (*embeddedUSearchVectorIndex)(nil)
