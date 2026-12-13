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

package collector

import (
	"context"
	"math"

	"github.com/fy0/bluge/search"
	"github.com/fy0/bluge/search/aggregations"
)

type collectorStore interface {
	// Add the document, and if the new store size exceeds the provided size
	// the last element is removed and returned.  If the size has not been
	// exceeded, nil is returned.
	AddNotExceedingSize(doc *search.DocumentMatch, size int) *search.DocumentMatch
	worstIfFull(size int) *search.DocumentMatch

	Final(skip int, fixup collectorFixup) (search.DocumentMatchCollection, error)
}

// PreAllocSizeSkipCap will cap preallocation to this amount when
// size+skip exceeds this value
var PreAllocSizeSkipCap = 1000

type collectorCompare func(i, j *search.DocumentMatch) int

type collectorFixup func(d *search.DocumentMatch) error

// TopNCollector collects the top N hits, optionally skipping some results
type TopNCollector struct {
	size        int
	skip        int
	sort        search.SortOrder
	results     search.DocumentMatchCollection
	reverse     bool
	backingSize int

	store collectorStore

	neededFields []string

	worst            *search.DocumentMatch
	searchAfter      *search.DocumentMatch
	scoreSort        bool
	scoredCandidates uint64
	totalCandidates  uint64
	partitions       int
	idComparisons    uint64
	idBlocksSkipped  uint64
	idValuesLoaded   uint64
}

// CheckDoneEvery controls how frequently we check the context deadline
const CheckDoneEvery = 1024

// NewTopNCollector builds a collector to find the top 'size' hits
// skipping over the first 'skip' hits
// ordering hits by the provided sort order
func NewTopNCollector(size, skip int, sort search.SortOrder) *TopNCollector {
	return newTopNCollector(size, skip, sort, false)
}

// NewTopNCollector builds a collector to find the top 'size' hits
// skipping over the first 'skip' hits
// ordering hits by the provided sort order
func NewTopNCollectorAfter(size int, sort search.SortOrder, after [][]byte, reverse bool) *TopNCollector {
	rv := newTopNCollector(size, 0, sort, reverse)
	rv.searchAfter = &search.DocumentMatch{
		SortValue: after,
	}
	rv.scoreSort = false

	return rv
}

const switchFromSliceToHeap = 10

func newTopNCollector(size, skip int, sort search.SortOrder, reverse bool) *TopNCollector {
	hc := &TopNCollector{
		size:    size,
		skip:    skip,
		sort:    sort,
		reverse: reverse,
	}
	hc.scoreSort = !reverse && sort.IsScoreDescending()

	// pre-allocate space on the store to avoid reslicing
	// unless the size + skip is too large, then cap it
	// everything should still work, just reslices as necessary
	hc.backingSize = size + skip + 1
	if size+skip > PreAllocSizeSkipCap {
		hc.backingSize = PreAllocSizeSkipCap + 1
	}

	compare := func(i, j *search.DocumentMatch) int {
		if hc.scoreSort {
			return hc.sort.CompareScore(i, j)
		}
		return hc.sort.Compare(i, j)
	}

	if size+skip > switchFromSliceToHeap {
		hc.store = newStoreHeap(hc.backingSize, compare)
	} else {
		hc.store = newStoreSlice(hc.backingSize, compare)
	}

	// these lookups traverse an interface, so do once up-front
	hc.neededFields = sort.Fields()

	return hc
}

func (hc *TopNCollector) Size() int {
	sizeInBytes := reflectStaticSizeTopNCollector + sizeOfPtr

	for _, entry := range hc.neededFields {
		sizeInBytes += len(entry) + sizeOfString
	}

	return sizeInBytes
}

func (hc *TopNCollector) BackingSize() int {
	return hc.backingSize
}

// ScoredCandidates reports how many matching documents Raw Top-N scored.
func (hc *TopNCollector) ScoredCandidates() uint64 { return hc.scoredCandidates }

// TotalCandidates reports the number of postings before block skipping.
func (hc *TopNCollector) TotalCandidates() uint64 { return hc.totalCandidates }

// Partitions reports the number of parallel partitions used, or zero for serial searches.
func (hc *TopNCollector) Partitions() int { return hc.partitions }

// IDComparisons counts direct ID comparisons against the Raw Top-N threshold.
func (hc *TopNCollector) IDComparisons() uint64 { return hc.idComparisons }

// IDBlocksSkipped counts Raw Top-N blocks ruled out by the ID bounds.
func (hc *TopNCollector) IDBlocksSkipped() uint64 { return hc.idBlocksSkipped }

// IDValuesLoaded counts full ID DocValues visits made by Raw Top-N.
func (hc *TopNCollector) IDValuesLoaded() uint64 { return hc.idValuesLoaded }

// Collect goes to the index to find the matching documents
func (hc *TopNCollector) Collect(ctx context.Context, aggs search.Aggregations,
	searcher search.Collectible) (search.DocumentMatchIterator, error) {
	var err error
	var next *search.DocumentMatch

	// ensure that we always close the searcher
	defer func() {
		_ = searcher.Close()
	}()

	searchContext := search.NewSearchContext(hc.backingSize+searcher.DocumentMatchPoolSize(), len(hc.sort))

	// add fields needed by aggregations
	hc.neededFields = append(hc.neededFields, aggs.Fields()...)
	bucket := search.NewBucket("", aggs)

	var perHit *search.Bucket
	var summarize func(uint64, float64)
	if len(aggs) > 0 {
		summarize = aggregations.ScoreSummary(bucket)
		if summarize == nil {
			perHit = bucket
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if hc.canUseRawTopN(perHit) {
		it, err := hc.tryRawTopN(ctx, searchContext, searcher, bucket, summarize)
		if err != nil || it != nil {
			return it, err
		}
	}

	var hitNumber int
	maxScore := math.Inf(-1)
	cutoff := hc.scoreCutoff(perHit)
	next, err = searcher.Next(searchContext)
	for err == nil && next != nil {
		if hitNumber%CheckDoneEvery == 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			default:
			}
		}

		hitNumber++
		next.HitNumber = hitNumber
		if summarize != nil && next.Score > maxScore {
			maxScore = next.Score
		}

		if reject, cause := cutoff.reject(next, hc.worst); cause != nil {
			return nil, cause
		} else if reject {
			searchContext.DocumentMatchPool.Put(next)
		} else if err = hc.collectSingle(searchContext, next, perHit); err != nil {
			return nil, err
		}

		next, err = searcher.Next(searchContext)
	}
	if err != nil {
		return nil, err
	}

	if summarize != nil {
		summarize(uint64(hitNumber), maxScore)
	}
	bucket.Finish()

	// finalize actual results
	err = hc.finalizeResults()
	if err != nil {
		return nil, err
	}

	rv := &TopNIterator{
		results: hc.results,
		bucket:  bucket,
		index:   0,
		err:     nil,
	}
	return rv, nil
}

func (hc *TopNCollector) canUseRawTopN(perHit *search.Bucket) bool {
	return hc.searchAfter == nil && perHit == nil && (hc.scoreSort || hc.sort.IsScoreThenID())
}

func (hc *TopNCollector) tryRawTopN(ctx context.Context, searchContext *search.Context,
	searcher search.Collectible, bucket *search.Bucket, summarize func(uint64, float64)) (search.DocumentMatchIterator, error) {
	size := hc.size + hc.skip
	if summarize != nil && size <= 0 {
		return nil, nil
	}
	var raw search.RawTopNResult
	var used bool
	var err error
	if provider, ok := searcher.(search.RawTopNOptionsProvider); ok {
		opts := search.RawTopNOptions{Size: size, Count: summarize != nil}
		if opts.Count {
			opts.CountThreshold = aggregations.CountThreshold(bucket)
		}
		if !hc.scoreSort {
			opts.Sort = hc.sort
		}
		raw, used, err = provider.RawTopNWithOptions(ctx, searchContext, opts)
	} else if provider, ok := searcher.(search.RawTopNProvider); ok && hc.scoreSort && summarize == nil {
		raw, used, err = provider.RawTopN(ctx, searchContext, size)
	}
	if err != nil || !used {
		return nil, err
	}
	if summarize != nil && len(raw.Matches) > 0 {
		// Read the best hit before applying the offset.
		summarize(raw.MatchCount, raw.Matches[0].Score)
	}
	hc.scoredCandidates = raw.ScoredCandidates
	hc.totalCandidates = raw.TotalCandidates
	hc.partitions = raw.Partitions
	hc.idComparisons = raw.IDComparisons
	hc.idBlocksSkipped = raw.IDBlocksSkipped
	hc.idValuesLoaded = raw.IDValuesLoaded
	return hc.finishRawTopN(raw.Matches, searchContext, bucket), nil
}

func (hc *TopNCollector) finishRawTopN(matches search.DocumentMatchCollection,
	searchContext *search.Context, bucket *search.Bucket) search.DocumentMatchIterator {
	skip := hc.skip
	if skip > len(matches) {
		skip = len(matches)
	}
	for _, match := range matches[:skip] {
		searchContext.DocumentMatchPool.Put(match)
	}
	matches = matches[skip:]
	if len(matches) > hc.size {
		for _, match := range matches[hc.size:] {
			searchContext.DocumentMatchPool.Put(match)
		}
		matches = matches[:hc.size]
	}
	for _, match := range matches {
		match.Complete(nil)
		if hc.scoreSort {
			hc.sort.Compute(match)
		}
	}
	hc.results = matches
	bucket.Finish()
	return &TopNIterator{results: hc.results, bucket: bucket}
}

func (hc *TopNCollector) collectSingle(ctx *search.Context, d *search.DocumentMatch, bucket *search.Bucket) error {
	var err error

	if len(hc.neededFields) > 0 {
		err = d.LoadDocumentValues(ctx, hc.neededFields)
		if err != nil {
			return err
		}
	}

	if !hc.scoreSort {
		// compute this hits sort value
		hc.sort.Compute(d)
	}

	// calculate aggregations
	if bucket != nil {
		bucket.Consume(d)
	}

	// support search after based pagination,
	// if this hit is <= the search after sort key
	// we should skip it
	if hc.searchAfter != nil {
		// exact sort order matches use hit number to break tie
		// but we want to allow for exact match, so we pretend
		hc.searchAfter.HitNumber = d.HitNumber
		if hc.sort.Compare(d, hc.searchAfter) <= 0 {
			ctx.DocumentMatchPool.Put(d)
			return nil
		}
	}

	// Compare against the actual last retained hit, even if nothing has
	// been evicted yet. The store owns this hit until the next insertion.
	if hc.worst != nil && hc.compare(d, hc.worst) >= 0 {
		ctx.DocumentMatchPool.Put(d)
		return nil
	}
	size := hc.size + hc.skip
	removed := hc.store.AddNotExceedingSize(d, size)
	hc.worst = hc.store.worstIfFull(size)
	if removed != nil {
		ctx.DocumentMatchPool.Put(removed)
	}
	return nil
}

func (hc *TopNCollector) compare(i, j *search.DocumentMatch) int {
	if hc.scoreSort {
		return hc.sort.CompareScore(i, j)
	}
	return hc.sort.Compare(i, j)
}

// finalizeResults starts with the heap containing the final top size+skip
// it now throws away the results to be skipped
// and does final doc id lookup (if necessary)
func (hc *TopNCollector) finalizeResults() error {
	var err error
	hc.results, err = hc.store.Final(hc.skip, func(doc *search.DocumentMatch) error {
		doc.Complete(nil)
		return nil
	})

	if hc.reverse {
		for i, j := 0, len(hc.results)-1; i < j; i, j = i+1, j-1 {
			hc.results[i], hc.results[j] = hc.results[j], hc.results[i]
		}
	}
	if hc.scoreSort {
		for _, doc := range hc.results {
			hc.sort.Compute(doc)
		}
	}

	return err
}
