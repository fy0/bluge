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
const embeddedFloat32Bytes = 4

func embeddedFlatByteLen(count int, dimensions uint32) (int, error) {
	stride := uint64(dimensions) * embeddedFloat32Bytes
	if stride == 0 || uint64(count) > uint64(math.MaxInt)/stride {
		return 0, fmt.Errorf("%w: embedded flat payload size", ErrVectorInvalidDimension)
	}
	return int(uint64(count) * stride), nil
}

func validateEmbeddedFlatPayload(payload segment.VectorPayload) error {
	size, err := embeddedFlatByteLen(len(payload.DocIDs), payload.Dimensions)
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

func buildEmbeddedFlatPayload(records []segment.VectorRecord) (segment.VectorPayload, error) {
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
	size, err := embeddedFlatByteLen(len(records), uint32(dimensions))
	if err != nil {
		return segment.VectorPayload{}, err
	}
	payload := segment.VectorPayload{
		Backend: embeddedFlatBackendName, Dimensions: uint32(dimensions), Similarity: similarity,
		DocIDs: make([]uint32, len(records)), Data: make([]byte, size),
	}
	for pos, record := range records {
		payload.DocIDs[pos] = record.DocNum
		encodeEmbeddedFlatRow(embeddedFlatRow(payload, pos), record.Values)
	}
	return payload, nil
}

func embeddedFlatRow(payload segment.VectorPayload, pos int) []byte {
	stride := int(payload.Dimensions) * embeddedFloat32Bytes
	start := pos * stride
	return payload.Data[start : start+stride]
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
	buf := make([]float32, s.payload.Dimensions)
	similarity := VectorSimilarity(s.payload.Similarity)
	score := func(pos int) {
		decodeEmbeddedFlatRow(embeddedFlatRow(s.payload, pos), buf)
		top.add(k, embeddedVectorCandidate{
			globalDoc: s.offset + uint64(s.payload.DocIDs[pos]), score: vectorScore(similarity, query, buf),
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
