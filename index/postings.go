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

package index

import (
	"fmt"
	"sync/atomic"

	segment "github.com/fy0/bluge/segment"
)

type postingsIterator struct {
	term               []byte
	field              string
	snapshot           *Snapshot
	dicts              []segment.Dictionary
	postings           []segment.PostingsList
	iterators          []segment.PostingsIterator
	segmentOffset      int
	includeFreq        bool
	includeNorm        bool
	includeTermVectors bool
	currPosting        segment.Posting
	nextID             uint64 // first target that does not require rewinding
	impactState        int8
	intersected        bool
	recycle            bool
}

func (i *postingsIterator) Size() int {
	sizeInBytes := reflectStaticSizeIndexSnapshotTermFieldReader + sizeOfPtr +
		len(i.term) +
		len(i.field) +
		sizeOfInt

	for _, entry := range i.postings {
		sizeInBytes += entry.Size()
	}

	for _, entry := range i.iterators {
		sizeInBytes += entry.Size()
	}

	if i.currPosting != nil {
		sizeInBytes += i.currPosting.Size()
	}

	return sizeInBytes
}

func (i *postingsIterator) Next() (segment.Posting, error) {
	// find the next hit
	for i.segmentOffset < len(i.iterators) {
		next, err := i.iterators[i.segmentOffset].Next()
		if err != nil {
			return nil, err
		}
		if next != nil {
			rvNumber := next.Number() + i.snapshot.offsets[i.segmentOffset]
			next.SetNumber(rvNumber)
			i.nextID = rvNumber + 1
			i.currPosting = next
			return next, nil
		}
		i.segmentOffset++
	}
	return nil, nil
}

// PostingBatchReader is only available when every segment can decode raw
// scoring inputs. Check before consuming any postings.
func (i *postingsIterator) PostingBatchReader() segment.PostingBatchReader {
	if !i.includeFreq || !i.includeNorm || i.includeTermVectors {
		return nil
	}
	for _, it := range i.iterators {
		if _, ok := it.(segment.PostingBatchReader); !ok {
			return nil
		}
	}
	return postingBatchReader{i}
}

type postingBatchReader struct{ *postingsIterator }

func (i postingBatchReader) NextBatch(dst []segment.RawPosting) (int, error) {
	for len(dst) > 0 && i.segmentOffset < len(i.iterators) {
		it := i.iterators[i.segmentOffset].(segment.PostingBatchReader)
		n, err := it.NextBatch(dst)
		if err != nil {
			return 0, err
		}
		if n == 0 {
			i.segmentOffset++
			continue
		}
		offset := i.snapshot.offsets[i.segmentOffset]
		for j := range dst[:n] {
			dst[j].Number += offset
		}
		i.nextID = dst[n-1].Number + 1
		return n, nil
	}
	return 0, nil
}

func (i *postingsIterator) Advance(number uint64) (segment.Posting, error) {
	// FIXME do something better
	// for now, if we need to seek backwards, then restart from the beginning
	if i.nextID > number {
		i2, err := i.snapshot.PostingsIterator(i.term, i.field,
			i.includeFreq, i.includeNorm, i.includeTermVectors)
		if err != nil {
			return nil, err
		}
		// Keep the live receiver out of the pool. Recycle its old state
		// through the replacement iterator after transferring ownership.
		other := i2.(*postingsIterator)
		*i, *other = *other, *i
		_ = other.Close()
	}
	segIndex, ldocNum := i.snapshot.segmentIndexAndLocalDocNumFromGlobal(number)
	if segIndex >= len(i.snapshot.segment) {
		return nil, fmt.Errorf("computed segment index %d out of bounds %d",
			segIndex, len(i.snapshot.segment))
	}
	// skip directly to the target segment
	i.segmentOffset = segIndex
	next, err := i.iterators[i.segmentOffset].Advance(ldocNum)
	if err != nil {
		return nil, err
	}
	if next == nil {
		// we jumped directly to the segment that should have contained it
		// but it wasn't there, so reuse Next() which should correctly
		// get the next hit after it (we moved i.segmentOffset)
		return i.Next()
	}

	rvNumber := next.Number() + i.snapshot.offsets[i.segmentOffset]
	next.SetNumber(rvNumber)
	i.nextID = rvNumber + 1
	i.currPosting = next
	return next, nil
}

func (i *postingsIterator) Count() uint64 {
	var rv uint64
	// Partition views keep the iterator prefix for global segment
	// numbering, but only the corresponding suffix of posting lists.
	first := len(i.iterators) - len(i.postings)
	for j, posting := range i.postings {
		if it, ok := i.iterators[first+j].(interface{ LiveTermCount() uint64 }); ok {
			rv += it.LiveTermCount()
		} else {
			rv += posting.Count()
		}
	}
	return rv
}

func (i *postingsIterator) Empty() bool {
	count := i.Count()
	return count == 0
}

func (i *postingsIterator) HasImpacts() bool {
	if i.impactState != 0 {
		return i.impactState > 0
	}
	foundImpacts := false
	for _, iterator := range i.iterators {
		if iterator == nil || iterator.Count() == 0 {
			continue
		}
		impacts, ok := iterator.(segment.ImpactPostingsIterator)
		if ok && impacts.HasImpacts() {
			foundImpacts = true
		}
	}
	if foundImpacts {
		i.impactState = 1
		return true
	}
	i.impactState = -1
	return false
}

func (i *postingsIterator) AdvanceShallow(number uint64) (
	uint64, []segment.Impact, bool, error) {
	if !i.HasImpacts() || len(i.snapshot.segment) == 0 {
		return 0, nil, false, nil
	}
	last := len(i.snapshot.segment) - 1
	end := i.snapshot.offsets[last] + i.snapshot.segment[last].segment.Count()
	if number >= end {
		return 0, nil, false, nil
	}
	segIndex, local := i.snapshot.segmentIndexAndLocalDocNumFromGlobal(number)
	for ; segIndex < len(i.iterators); segIndex++ {
		iterator := i.iterators[segIndex]
		if iterator == nil || iterator.Count() == 0 {
			local = 0
			continue
		}
		if impacts, ok := iterator.(segment.ImpactPostingsIterator); ok && impacts.HasImpacts() {
			blockEnd, values, exists, err := impacts.AdvanceShallow(local)
			if err != nil {
				return 0, nil, false, err
			}
			if exists {
				return blockEnd + i.snapshot.offsets[segIndex], values, true, nil
			}
		} else {
			// A low-cardinality term deliberately carries no impact table.  Expose
			// the remainder of this segment as an unskippable block so other
			// segments can still use Block-Max.
			segmentCount := i.snapshot.segment[segIndex].segment.Count()
			if segmentCount > 0 {
				return i.snapshot.offsets[segIndex] + segmentCount - 1, nil, true, nil
			}
		}
		local = 0
	}
	return 0, nil, false, nil
}

func (i *postingsIterator) Close() error {
	if snapshot := i.snapshot; snapshot != nil {
		i.snapshot = nil
		atomic.AddUint64(&snapshot.parent.stats.TotTermSearchersFinished, uint64(1))
		snapshot.recyclePostingsIterator(i)
	}
	return nil
}
