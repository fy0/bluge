//  Copyright (c) 2020 The Bluge Authors.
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

package aggregations

import "github.com/fy0/bluge/search"

const countKey = "count"

var staticCount = []float64{1}

type countingSource struct{}

func (*countingSource) Fields() []string {
	return nil
}

func (*countingSource) Numbers(_ *search.DocumentMatch) []float64 {
	return staticCount
}

var countSource = &countingSource{}

func CountMatches() *SingleValueMetric {
	return Sum(countSource)
}

// CountMatchesUpTo reports a lower bound once the count exceeds a positive
// limit. Zero requests the ordinary exact count.
func CountMatchesUpTo(limit uint64) *SingleValueMetric {
	c := CountMatches()
	c.countLimit = limit
	return c
}

// CountThreshold is the largest count requested by a summary-only bucket.
// Any exact counter, including one under another name, requires a full count.
func CountThreshold(bucket *search.Bucket) uint64 {
	var limit uint64
	for _, calc := range bucket.Aggregations() {
		if c, ok := calc.(*SingleValueCalculator); ok && c.src == countSource {
			if c.countLimit == 0 {
				return 0
			}
			limit = max(limit, c.countLimit)
		}
	}
	return limit
}
