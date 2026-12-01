//  Copyright (c) 2020 Couchbase, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// 		http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package zap

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
)

type memUvarintReader struct {
	C int // index of next byte to read from S
	S []byte
}

func newMemUvarintReader(s []byte) *memUvarintReader {
	return &memUvarintReader{S: s}
}

// Len returns the number of unread bytes.
func (r *memUvarintReader) Len() int {
	return len(r.S) - r.C
}

func (r *memUvarintReader) ReadUvarint() (uint64, error) {
	if r.C >= len(r.S) {
		return 0, io.ErrUnexpectedEOF
	}
	value, size := binary.Uvarint(r.S[r.C:])
	if size <= 0 {
		if size < 0 {
			return 0, fmt.Errorf("memUvarintReader overflow")
		}
		return 0, io.ErrUnexpectedEOF
	}
	r.C += size
	return value, nil
}

func (r *memUvarintReader) readBytes(count uint64) ([]byte, error) {
	if count > math.MaxInt {
		return nil, io.ErrUnexpectedEOF
	}
	start := r.C
	if err := r.SkipBytes(int(count)); err != nil {
		return nil, err
	}
	return r.S[start:r.C], nil
}

func (r *memUvarintReader) SkipBytes(count int) error {
	if count < 0 || count > r.Len() {
		return io.ErrUnexpectedEOF
	}
	r.C += count
	return nil
}

func (r *memUvarintReader) Reset(s []byte) {
	r.C = 0
	r.S = s
}
