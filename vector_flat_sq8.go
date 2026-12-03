package bluge

import (
	"encoding/binary"
	"math"
)

func flatSQ8RowStride(dims int) int { return 4 + dims }

func encodeFlatSQ8Row(dst []byte, vector []float32) {
	var maxAbs float64
	for _, value := range vector {
		maxAbs = max(maxAbs, math.Abs(float64(value)))
	}
	if !(maxAbs > 0) {
		clear(dst)
		return
	}
	scale := float32(maxAbs / 127.0)
	inv := 127.0 / maxAbs
	binary.LittleEndian.PutUint32(dst[:4], math.Float32bits(scale))
	for pos, value := range vector {
		quantized := max(-127, min(127, math.Round(float64(value)*inv)))
		dst[4+pos] = byte(int8(quantized))
	}
}

func decodeFlatSQ8Row(src []byte, dst []float32) {
	scale := math.Float32frombits(binary.LittleEndian.Uint32(src[:4]))
	for pos := range dst {
		dst[pos] = float32(int8(src[4+pos])) * scale
	}
}

func flatQueryNormSq(query []float32) float64 {
	var normSq float64
	for _, value := range query {
		normSq += float64(value) * float64(value)
	}
	return normSq
}

func vectorScoreSQ8(similarity VectorSimilarity, query []float32, queryNormSq float64, row []byte) float64 {
	scale := float64(math.Float32frombits(binary.LittleEndian.Uint32(row[:4])))
	data := row[4:]
	switch similarity {
	case VectorCosine:
		if scale == 0 || queryNormSq == 0 {
			return 0
		}
		var dot, normSq float64
		for pos, value := range query {
			raw := float64(int8(data[pos]))
			dot += float64(value) * raw
			normSq += raw * raw
		}
		if normSq == 0 {
			return 0
		}
		return dot / math.Sqrt(queryNormSq*normSq)
	case VectorDot:
		if scale == 0 {
			return 0
		}
		var dot float64
		for pos, value := range query {
			dot += float64(value) * float64(int8(data[pos]))
		}
		return dot * scale
	case VectorL2:
		var dist float64
		for pos, value := range query {
			delta := float64(value) - float64(int8(data[pos]))*scale
			dist += delta * delta
		}
		return -dist
	default:
		return math.Inf(-1)
	}
}
