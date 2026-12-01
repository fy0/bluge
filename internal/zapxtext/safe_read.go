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

func validateFST(data []byte) error {
	if len(data) < fstHeaderSize+fstFooterSize || binary.LittleEndian.Uint64(data) != 1 {
		return errInvalidFST
	}
	end := len(data) - fstFooterSize
	root := binary.LittleEndian.Uint64(data[end+8:])
	if binary.LittleEndian.Uint64(data[end:]) > math.MaxInt ||
		(root != 0 && (root < fstHeaderSize || root >= uint64(end))) {
		return errInvalidFST
	}

	states := data[fstHeaderSize:end]
	required := make([]uint64, (len(states)+63)/64)
	if root != 0 {
		setRequiredTarget(required, int(root-fstHeaderSize))
	}
	for len(states) > 0 {
		top := len(states) - 1
		start, err := validateFSTState(states, required, top+fstHeaderSize == int(root))
		if err != nil {
			return err
		}
		if hasRequiredTarget(required, start, top) {
			return errInvalidFST
		}
		states = states[:start]
	}
	return nil
}

func setRequiredTarget(bits []uint64, idx int) {
	bits[idx>>6] |= 1 << (uint(idx) & 63)
}

func hasRequiredTarget(bits []uint64, start, end int) bool {
	for idx := start; idx < end; idx++ {
		if bits[idx>>6]&(1<<(uint(idx)&63)) != 0 {
			return true
		}
	}
	return false
}

func validateFSTState(state []byte, required []uint64, isRoot bool) (int, error) {
	const single, nextOrFinal, countMask = 0x80, 0x40, 0x3f
	pos := len(state) - 1
	flags := state[pos]
	count := int(flags & countMask)
	if flags&single != 0 {
		if count == 0 {
			pos--
		}
		if flags&nextOrFinal != 0 {
			if pos <= 0 {
				return 0, errInvalidFST
			}
			return pos, nil
		}
		return validateFSTTransitions(state, required, pos, 1, 0, false)
	}
	if count == 0 {
		pos--
		if pos < 0 {
			return 0, errInvalidFST
		}
		count = int(state[pos])
		if count == 1 {
			count = 256
		}
	}
	final := flags&nextOrFinal != 0
	if !final && count == 0 && !isRoot {
		return 0, errInvalidFST
	}
	return validateFSTTransitions(state, required, pos, count, count, final)
}

func validateFSTTransitions(state []byte, required []uint64, pos, count, keys int, final bool) (int, error) {
	if pos <= 0 {
		return 0, errInvalidFST
	}
	pack := state[pos-1]
	destWidth, outWidth := int(pack>>4), int(pack&0x0f)
	keyStart := pos - 1 - keys
	destStart := keyStart - count*destWidth
	start := destStart - count*outWidth
	if final {
		start -= outWidth
	}
	if start < 0 || destWidth > 8 || outWidth > 8 {
		return 0, errInvalidFST
	}
	for key := keyStart + 1; key < pos-1; key++ {
		if state[key] >= state[key-1] {
			return 0, errInvalidFST
		}
	}
	for offset := destStart; offset < keyStart; offset += destWidth {
		var packed [8]byte
		copy(packed[:], state[offset:offset+destWidth])
		delta := binary.LittleEndian.Uint64(packed[:])
		if delta > uint64(start) {
			return 0, errInvalidFST
		}
		if delta != 0 {
			setRequiredTarget(required, start-int(delta))
		}
	}
	return start, nil
}
