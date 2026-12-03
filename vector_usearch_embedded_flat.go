package bluge

import (
	"cmp"
	"container/heap"
	"encoding/binary"
	"fmt"
	"math"

	"github.com/fy0/bluge/segment"
)

const embeddedFlatBackendName = "usearch-flat"
const embeddedFlatSQ8BackendName = "usearch-flat-sq8"
const embeddedFloat32Bytes = 4

func (b *EmbeddedUSearchVectorBackend) flatBackendName() string {
	if b.options.Quantization == VectorQuantizationSQ8 {
		return embeddedFlatSQ8BackendName
	}
	return embeddedFlatBackendName
}

func embeddedFlatByteLen(count int, dimensions uint32, backend string) (int, error) {
	stride := uint64(dimensions) * embeddedFloat32Bytes
	if backend == embeddedFlatSQ8BackendName {
		stride = 4 + uint64(dimensions)
	}
	if dimensions == 0 || uint64(count) > uint64(math.MaxInt)/stride {
		return 0, fmt.Errorf("%w: embedded flat payload size", ErrVectorInvalidDimension)
	}
	return int(uint64(count) * stride), nil
}

func validateEmbeddedFlatPayload(payload segment.VectorPayload) error {
	size, err := embeddedFlatByteLen(len(payload.DocIDs), payload.Dimensions, payload.Backend)
	if err != nil {
		return err
	}
	if len(payload.Data) != size {
		return fmt.Errorf("embedded flat payload length: got %d bytes, want %d", len(payload.Data), size)
	}
	return validateEmbeddedSimilarity(payload.Similarity)
}

func validateEmbeddedSimilarity(similarity string) error {
	if !validVectorSimilarity(VectorSimilarity(similarity)) {
		return fmt.Errorf("unsupported embedded vector similarity %q", similarity)
	}
	return nil
}

func buildEmbeddedFlatPayload(records []segment.VectorRecord, backend string) (segment.VectorPayload, error) {
	dimensions := len(records[0].Values)
	if dimensions == 0 || uint64(dimensions) > math.MaxUint32 {
		return segment.VectorPayload{}, fmt.Errorf("%w: embedded flat payload dimensions %d", ErrVectorInvalidDimension, dimensions)
	}
	similarity := records[0].Similarity
	if err := validateEmbeddedSimilarity(similarity); err != nil {
		return segment.VectorPayload{}, err
	}
	for _, record := range records {
		if len(record.Values) != dimensions {
			return segment.VectorPayload{}, fmt.Errorf("%w: embedded flat document %d", ErrVectorInvalidDimension, record.DocNum)
		}
		if record.Similarity != similarity {
			return segment.VectorPayload{}, fmt.Errorf("inconsistent embedded vector similarity for document %d", record.DocNum)
		}
	}
	size, err := embeddedFlatByteLen(len(records), uint32(dimensions), backend)
	if err != nil {
		return segment.VectorPayload{}, err
	}
	payload := segment.VectorPayload{
		Backend: backend, Dimensions: uint32(dimensions), Similarity: similarity,
		DocIDs: make([]uint32, len(records)), Data: make([]byte, size),
	}
	for pos, record := range records {
		payload.DocIDs[pos] = record.DocNum
		encodeEmbeddedFlatPayloadRow(payload, pos, record.Values)
	}
	return payload, nil
}

func embeddedFlatRow(payload segment.VectorPayload, pos int) []byte {
	stride := int(payload.Dimensions) * embeddedFloat32Bytes
	if payload.Backend == embeddedFlatSQ8BackendName {
		stride = flatSQ8RowStride(int(payload.Dimensions))
	}
	start := pos * stride
	return payload.Data[start : start+stride]
}

func encodeEmbeddedFlatPayloadRow(payload segment.VectorPayload, pos int, vector []float32) {
	row := embeddedFlatRow(payload, pos)
	if payload.Backend == embeddedFlatSQ8BackendName {
		encodeFlatSQ8Row(row, vector)
	} else {
		encodeEmbeddedFlatRow(row, vector)
	}
}

func encodeEmbeddedFlatRow(data []byte, vector []float32) {
	for pos, value := range vector {
		binary.LittleEndian.PutUint32(data[pos*embeddedFloat32Bytes:], math.Float32bits(value))
	}
}

func decodeEmbeddedFlatRow(data []byte, vector []float32) {
	for pos := range vector {
		vector[pos] = math.Float32frombits(binary.LittleEndian.Uint32(data[pos*embeddedFloat32Bytes:]))
	}
}

func (s embeddedUSearchSegment) searchFlat(query []float32, k int, allowedKeys []uint64,
	filtered bool) []embeddedVectorCandidate {
	if k <= 0 {
		return nil
	}
	top := embeddedFlatTopK{heap: make(embeddedFlatCandidateHeap, 0, min(k, len(s.payload.DocIDs)))}
	similarity := VectorSimilarity(s.payload.Similarity)
	var rowScore func(int) float64
	if s.payload.Backend == embeddedFlatSQ8BackendName {
		queryNormSq := flatQueryNormSq(query)
		rowScore = func(pos int) float64 {
			return vectorScoreSQ8(similarity, query, queryNormSq, embeddedFlatRow(s.payload, pos))
		}
	} else {
		buf := make([]float32, s.payload.Dimensions)
		rowScore = func(pos int) float64 {
			decodeEmbeddedFlatRow(embeddedFlatRow(s.payload, pos), buf)
			return vectorScore(similarity, query, buf)
		}
	}
	score := func(pos int) {
		top.add(k, embeddedVectorCandidate{
			globalDoc: s.offset + uint64(s.payload.DocIDs[pos]), score: rowScore(pos),
		})
	}
	if filtered {
		for _, key := range allowedKeys {
			score(int(key - 1))
		}
	} else {
		for pos, doc := range s.payload.DocIDs {
			if s.deleted == nil || !s.deleted.Contains(doc) {
				score(pos)
			}
		}
	}
	return append(top.heap, top.ties...)
}

type embeddedFlatCandidateHeap []embeddedVectorCandidate

func (h embeddedFlatCandidateHeap) Len() int { return len(h) }

func (h embeddedFlatCandidateHeap) Less(first, second int) bool {
	return worseEmbeddedFlatCandidate(h[first], h[second])
}

func (h embeddedFlatCandidateHeap) Swap(first, second int) { h[first], h[second] = h[second], h[first] }

func (h *embeddedFlatCandidateHeap) Push(candidate any) {
	*h = append(*h, candidate.(embeddedVectorCandidate))
}

func (h *embeddedFlatCandidateHeap) Pop() any {
	last := len(*h) - 1
	candidate := (*h)[last]
	*h = (*h)[:last]
	return candidate
}

func worseEmbeddedFlatCandidate(first, second embeddedVectorCandidate) bool {
	if order := cmp.Compare(first.score, second.score); order != 0 {
		return order < 0
	}
	return first.globalDoc > second.globalDoc
}

type embeddedFlatTopK struct {
	heap embeddedFlatCandidateHeap
	ties []embeddedVectorCandidate
}

// Keep the heap bounded by k, but pass cutoff ties to rankCandidates for exact ID ordering.
func (top *embeddedFlatTopK) add(k int, candidate embeddedVectorCandidate) {
	if len(top.heap) < k {
		heap.Push(&top.heap, candidate)
		return
	}
	cutoff := top.heap[0]
	if worseEmbeddedFlatCandidate(cutoff, candidate) {
		top.heap[0] = candidate
		heap.Fix(&top.heap, 0)
		if top.heap[0].score != cutoff.score {
			top.ties = top.ties[:0]
			return
		}
		candidate = cutoff
	}
	if candidate.score == top.heap[0].score {
		top.ties = append(top.ties, candidate)
	}
}
