package bluge

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"runtime"
	"unsafe"

	"github.com/fy0/bluge/segment"
)

type embeddedMergeInput struct {
	segment.VectorMergeInput
	live int
}

type embeddedMergePlan struct {
	inputs     []embeddedMergeInput
	live       int
	dimensions uint32
	similarity string
}

func (b *EmbeddedUSearchVectorBackend) MergeVectorPayload(field string,
	inputs []segment.VectorMergeInput) (segment.VectorPayload, error) {
	if err := b.validateFlatThreshold(); err != nil {
		return segment.VectorPayload{}, err
	}
	plan, err := planEmbeddedMerge(inputs)
	if err != nil || plan.live == 0 {
		return segment.VectorPayload{}, err
	}
	if plan.live < b.flatThreshold || b.options.Quantization == VectorQuantizationSQ8 {
		return b.mergeEmbeddedFlat(plan)
	}
	options, err := b.options.normalized()
	if err != nil {
		return segment.VectorPayload{}, err
	}
	if !validUSearchQuantizationForSimilarity(options.Quantization, VectorSimilarity(plan.similarity)) {
		return segment.VectorPayload{}, fmt.Errorf(
			"usearch quantization %q does not support similarity %q", options.Quantization, plan.similarity)
	}
	baseIdx := plan.incrementalBase(options)
	if baseIdx >= 0 {
		base := plan.inputs[baseIdx]
		if base.live == len(base.Payload.DocIDs) && base.live == plan.live {
			docIDs := make([]uint32, plan.live)
			for pos, doc := range base.Payload.DocIDs {
				docIDs[pos] = uint32(base.NewDocNums[doc])
			}
			return plan.payload(vectorBackendUSearchName, docIDs, bytes.Clone(base.Payload.Data)), nil
		}
	}
	api, err := loadUSearchAPI(b.libraryPath)
	if err != nil {
		return segment.VectorPayload{}, err
	}
	if baseIdx >= 0 {
		return mergeEmbeddedIncremental(api, plan, baseIdx)
	}
	return rebuildEmbeddedHNSW(api, field, plan, options)
}

func planEmbeddedMerge(inputs []segment.VectorMergeInput) (embeddedMergePlan, error) {
	if len(inputs) == 0 {
		return embeddedMergePlan{}, nil
	}
	first := inputs[0].Payload
	if first.Dimensions == 0 || uint64(first.Dimensions) > uint64(math.MaxInt) {
		return embeddedMergePlan{}, fmt.Errorf("%w: embedded merge dimensions %d", ErrVectorInvalidDimension, first.Dimensions)
	}
	if err := validateEmbeddedSimilarity(first.Similarity); err != nil {
		return embeddedMergePlan{}, err
	}
	plan := embeddedMergePlan{
		inputs: make([]embeddedMergeInput, len(inputs)), dimensions: first.Dimensions, similarity: first.Similarity,
	}
	for pos, input := range inputs {
		if input.Payload.Dimensions != plan.dimensions || input.Payload.Similarity != plan.similarity {
			return embeddedMergePlan{}, fmt.Errorf("inconsistent embedded vector merge input %d", pos)
		}
		live, err := validateEmbeddedMergeInput(input)
		if err != nil {
			return embeddedMergePlan{}, err
		}
		plan.inputs[pos] = embeddedMergeInput{VectorMergeInput: input, live: live}
		plan.live += live
	}
	return plan, nil
}

func validateEmbeddedMergeInput(input segment.VectorMergeInput) (int, error) {
	switch input.Payload.Backend {
	case vectorBackendUSearchName:
	case embeddedFlatBackendName, embeddedFlatSQ8BackendName:
		if err := validateEmbeddedFlatPayload(input.Payload); err != nil {
			return 0, err
		}
	default:
		return 0, fmt.Errorf("cannot merge embedded vector backend %q", input.Payload.Backend)
	}
	live := 0
	for _, doc := range input.Payload.DocIDs {
		if uint64(doc) >= uint64(len(input.NewDocNums)) {
			return 0, embeddedDocOutOfBounds(doc)
		}
		mapped := input.NewDocNums[doc]
		if mapped != math.MaxUint64 {
			if mapped > math.MaxUint32 {
				return 0, fmt.Errorf("embedded vector mapped document %d out of bounds", mapped)
			}
			live++
		}
	}
	return live, nil
}

func embeddedDocOutOfBounds(doc uint32) error {
	return fmt.Errorf("embedded vector document %d out of bounds", doc)
}

func (plan embeddedMergePlan) payload(backend string, docs []uint32, data []byte) segment.VectorPayload {
	return segment.VectorPayload{
		Backend: backend, Dimensions: plan.dimensions, Similarity: plan.similarity, DocIDs: docs, Data: data,
	}
}

func (b *EmbeddedUSearchVectorBackend) mergeEmbeddedFlat(plan embeddedMergePlan) (segment.VectorPayload, error) {
	backend := b.flatBackendName()
	size, err := embeddedFlatByteLen(plan.live, plan.dimensions, backend)
	if err != nil {
		return segment.VectorPayload{}, err
	}
	payload := plan.payload(backend, make([]uint32, plan.live), make([]byte, size))
	var api usearchNativeAPI
	pos := 0
	for _, input := range plan.inputs {
		if api == nil && input.live > 0 && input.Payload.Backend == vectorBackendUSearchName {
			api, err = loadUSearchAPI(b.libraryPath)
			if err != nil {
				return segment.VectorPayload{}, err
			}
		}
		err = visitEmbeddedMergeRows(api, input, backend, func(doc uint32, raw []byte, vector []float32) error {
			if raw != nil {
				copy(embeddedFlatRow(payload, pos), raw)
			} else {
				encodeEmbeddedFlatPayloadRow(payload, pos, vector)
			}
			payload.DocIDs[pos] = doc
			pos++
			return nil
		})
		if err != nil {
			return segment.VectorPayload{}, err
		}
	}
	return payload, nil
}

func visitEmbeddedMergeRows(api usearchNativeAPI, input embeddedMergeInput, targetBackend string,
	visit func(doc uint32, raw []byte, vector []float32) error) error {
	if input.live == 0 {
		return nil
	}
	payload := input.Payload
	var source unsafe.Pointer
	var vector []float32
	if payload.Backend == vectorBackendUSearchName {
		source = api.viewBuffer(payload.Data)
		if source == nil {
			return errors.New("open vector payload failed")
		}
		defer func() {
			api.destroy(source)
			runtime.KeepAlive(payload.Data)
		}()
	}
	if source != nil || payload.Backend != targetBackend {
		vector = make([]float32, payload.Dimensions)
	}
	for pos, doc := range payload.DocIDs {
		mapped := input.NewDocNums[doc]
		if mapped == math.MaxUint64 {
			continue
		}
		var raw []byte
		if source != nil {
			if err := getEmbeddedMergeVector(api, source, uint64(pos+1), vector); err != nil {
				return err
			}
		} else {
			row := embeddedFlatRow(payload, pos)
			switch payload.Backend {
			case targetBackend:
				raw = row
			case embeddedFlatSQ8BackendName:
				decodeFlatSQ8Row(row, vector)
			default:
				decodeEmbeddedFlatRow(row, vector)
			}
		}
		if err := visit(uint32(mapped), raw, vector); err != nil {
			return err
		}
	}
	return nil
}

func getEmbeddedMergeVector(api usearchNativeAPI, handle unsafe.Pointer, key uint64, vector []float32) error {
	return usearchNativeStatus(api, handle, api.get(handle, key, vector), "get merge")
}

func rebuildEmbeddedHNSW(api usearchNativeAPI, field string,
	plan embeddedMergePlan, options USearchVectorOptions) (segment.VectorPayload, error) {
	target := api.create(uintptr(plan.dimensions), usearchMetric(VectorSimilarity(plan.similarity)),
		usearchQuantization(options.Quantization), uintptr(options.Connectivity),
		uintptr(options.ExpansionAdd), uintptr(options.ExpansionSearch))
	if target == nil {
		return segment.VectorPayload{}, fmt.Errorf("create merged embedded usearch field %q failed", field)
	}
	defer api.destroy(target)
	return finishEmbeddedHNSWMerge(api, target, plan, -1, embeddedMergeSlots{docs: make([]uint32, plan.live), nextKey: 1})
}

type embeddedMergeSlots struct {
	docs     []uint32
	holes    []uint64
	nextKey  uint64
	overflow []embeddedMergeRow
}

type embeddedMergeRow struct {
	doc    uint32
	vector []float32
}

func (slots *embeddedMergeSlots) takeKey() uint64 {
	if len(slots.holes) > 0 {
		key := slots.holes[0]
		slots.holes = slots.holes[1:]
		return key
	}
	key := slots.nextKey
	slots.nextKey++
	return key
}

func finishEmbeddedHNSWMerge(api usearchNativeAPI, target unsafe.Pointer, plan embeddedMergePlan,
	baseIdx int, slots embeddedMergeSlots) (segment.VectorPayload, error) {
	if err := usearchNativeStatus(api, target, api.reserve(target, plan.live), "reserve merge"); err != nil {
		return segment.VectorPayload{}, err
	}
	adder := newUSearchBatchAdder(api, target, int(plan.dimensions))
	if err := addEmbeddedMergeRows(api, adder, plan.inputs, baseIdx, &slots); err != nil {
		return segment.VectorPayload{}, err
	}
	if err := adder.Flush(); err != nil {
		return segment.VectorPayload{}, err
	}
	if len(slots.holes) != 0 || slots.nextKey <= uint64(plan.live) || api.size(target) != plan.live {
		return segment.VectorPayload{}, errors.New("embedded merge did not fill the expected vector keys")
	}
	data, err := serializeUSearchIndex(api, target)
	if err != nil {
		return segment.VectorPayload{}, fmt.Errorf("serialize merged embedded payload: %w", err)
	}
	return plan.payload(vectorBackendUSearchName, slots.docs, data), nil
}

func addEmbeddedMergeRows(api usearchNativeAPI, adder *usearchBatchAdder, inputs []embeddedMergeInput,
	baseIdx int, slots *embeddedMergeSlots) error {
	add := func(doc uint32, _ []byte, vector []float32) error {
		key := slots.takeKey()
		if key > uint64(len(slots.docs)) {
			return errors.New("embedded merge exhausted vector keys")
		}
		slots.docs[key-1] = doc
		return adder.Add(key, vector)
	}
	for _, row := range slots.overflow {
		if err := add(row.doc, nil, row.vector); err != nil {
			return err
		}
	}
	for pos, input := range inputs {
		if pos != baseIdx {
			if err := visitEmbeddedMergeRows(api, input, vectorBackendUSearchName, add); err != nil {
				return err
			}
		}
	}
	return nil
}
