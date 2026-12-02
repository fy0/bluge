package zap

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"

	"github.com/golang/snappy"
)

func decodeSnappy(dst, encoded []byte) ([]byte, error) {
	decodedLen, err := snappy.DecodedLen(encoded)
	if err != nil {
		return nil, err
	}
	if (uint64(decodedLen)+31)/32 > uint64(len(encoded)) {
		return nil, fmt.Errorf("snappy decoded length %d exceeds input bounds", decodedLen)
	}
	return snappy.Decode(dst, encoded)
}

func validPostingRuns(data []byte) bool {
	const runCookie = 12347
	if len(data) < 4 || binary.LittleEndian.Uint16(data) != runCookie {
		return true
	}
	count := int(binary.LittleEndian.Uint16(data[2:])) + 1
	reader := newMemUvarintReader(data[4:])
	runs, err := reader.readBytes(uint64((count + 7) / 8))
	if err != nil {
		return false
	}
	keys, err := reader.readBytes(uint64(count * 4))
	if err != nil {
		return false
	}
	if count >= 4 && reader.SkipBytes(count*4) != nil {
		return false
	}
	for container := range count {
		if runs[container/8]&(1<<(container%8)) != 0 {
			if !validRunIntervals(reader) {
				return false
			}
			continue
		}
		cardinality := int(binary.LittleEndian.Uint16(keys[container*4+2:])) + 1
		if reader.SkipBytes(min(cardinality, 4096)*2) != nil {
			return false
		}
	}
	return true
}

func validRunIntervals(reader *memUvarintReader) bool {
	header, err := reader.readBytes(2)
	if err != nil {
		return false
	}
	count := uint64(binary.LittleEndian.Uint16(header))
	intervals, err := reader.readBytes(count * 4)
	if err != nil || count == 0 || len(intervals)+2 >= 8192 {
		return false
	}
	for len(intervals) > 0 {
		start := uint32(binary.LittleEndian.Uint16(intervals))
		length := uint32(binary.LittleEndian.Uint16(intervals[2:]))
		if start+length > math.MaxUint16 {
			return false
		}
		intervals = intervals[4:]
	}
	return true
}

const fstHeaderSize = 16
const fstFooterSize = 16

var errInvalidFST = errors.New("invalid dictionary FST state encoding")

func validateFSTBounds(data []byte) error {
	if len(data) < fstHeaderSize+fstFooterSize || binary.LittleEndian.Uint64(data) != 1 {
		return errInvalidFST
	}
	end := len(data) - fstFooterSize
	root := binary.LittleEndian.Uint64(data[end+8:])
	if binary.LittleEndian.Uint64(data[end:]) > math.MaxInt ||
		(root != 0 && (root < fstHeaderSize || root >= uint64(end))) {
		return errInvalidFST
	}
	return nil
}
