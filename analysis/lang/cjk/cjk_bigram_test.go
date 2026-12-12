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

package cjk

import (
	"reflect"
	"testing"

	"github.com/fy0/bluge/analysis"
	"github.com/fy0/bluge/analysis/tokenizer"
)

func TestBigramRunBoundaries(t *testing.T) {
	for _, suffix := range []string{"", " tsstrip.wasm 集成", "Go", " 集成", "，集成"} {
		const prefix = "TypeScript 语法剥离"
		for _, singles := range []bool{true, false} {
			tokenize := func(s string) analysis.TokenStream {
				return NewBigramFilter(singles).Filter(tokenizer.NewUnicodeTokenizer().Tokenize([]byte(s)))
			}
			want := tokenize(prefix)
			got := tokenize(prefix + suffix)
			if len(got) < len(want) || !reflect.DeepEqual(got[:len(want)], want) {
				t.Errorf("suffix %q, unigrams %t: expected prefix %s, got %s", suffix, singles, want, got)
				continue
			}
			last := want[len(want)-1]
			if singles && (string(last.Term) != "离" || last.Type != analysis.Single ||
				last.PositionIncr != 1 || last.Start != len(prefix)-len("离") || last.End != len(prefix)) {
				t.Errorf("unexpected final unigram %v", last)
			}
		}
	}
}

func TestCJKBigramFilter(t *testing.T) {
	tests := []struct {
		outputUnigram bool
		input         analysis.TokenStream
		output        analysis.TokenStream
	}{
		// first test that non-adjacent terms are not combined
		{
			outputUnigram: false,
			input: analysis.TokenStream{
				&analysis.Token{
					Term:         []byte("こ"),
					Type:         analysis.Ideographic,
					PositionIncr: 1,
					Start:        0,
					End:          3,
				},
				&analysis.Token{
					Term:         []byte("ん"),
					Type:         analysis.Ideographic,
					PositionIncr: 1,
					Start:        5,
					End:          8,
				},
			},
			output: analysis.TokenStream{
				&analysis.Token{
					Term:         []byte("こ"),
					Type:         analysis.Single,
					PositionIncr: 1,
					Start:        0,
					End:          3,
				},
				&analysis.Token{
					Term:         []byte("ん"),
					Type:         analysis.Single,
					PositionIncr: 1,
					Start:        5,
					End:          8,
				},
			},
		},
		{
			outputUnigram: false,
			input: analysis.TokenStream{
				&analysis.Token{
					Term:         []byte("こ"),
					Type:         analysis.Ideographic,
					PositionIncr: 1,
					Start:        0,
					End:          3,
				},
				&analysis.Token{
					Term:         []byte("ん"),
					Type:         analysis.Ideographic,
					PositionIncr: 1,
					Start:        3,
					End:          6,
				},
				&analysis.Token{
					Term:         []byte("に"),
					Type:         analysis.Ideographic,
					PositionIncr: 1,
					Start:        6,
					End:          9,
				},
				&analysis.Token{
					Term:         []byte("ち"),
					Type:         analysis.Ideographic,
					PositionIncr: 1,
					Start:        9,
					End:          12,
				},
				&analysis.Token{
					Term:         []byte("は"),
					Type:         analysis.Ideographic,
					PositionIncr: 1,
					Start:        12,
					End:          15,
				},
				&analysis.Token{
					Term:         []byte("世"),
					Type:         analysis.Ideographic,
					PositionIncr: 1,
					Start:        15,
					End:          18,
				},
				&analysis.Token{
					Term:         []byte("界"),
					Type:         analysis.Ideographic,
					PositionIncr: 1,
					Start:        18,
					End:          21,
				},
			},
			output: analysis.TokenStream{
				&analysis.Token{
					Term:         []byte("こん"),
					Type:         analysis.Double,
					PositionIncr: 1,
					Start:        0,
					End:          6,
				},
				&analysis.Token{
					Term:         []byte("んに"),
					Type:         analysis.Double,
					PositionIncr: 1,
					Start:        3,
					End:          9,
				},
				&analysis.Token{
					Term:         []byte("にち"),
					Type:         analysis.Double,
					PositionIncr: 1,
					Start:        6,
					End:          12,
				},
				&analysis.Token{
					Term:         []byte("ちは"),
					Type:         analysis.Double,
					PositionIncr: 1,
					Start:        9,
					End:          15,
				},
				&analysis.Token{
					Term:         []byte("は世"),
					Type:         analysis.Double,
					PositionIncr: 1,
					Start:        12,
					End:          18,
				},
				&analysis.Token{
					Term:         []byte("世界"),
					Type:         analysis.Double,
					PositionIncr: 1,
					Start:        15,
					End:          21,
				},
			},
		},
		{
			outputUnigram: true,
			input: analysis.TokenStream{
				&analysis.Token{
					Term:         []byte("こ"),
					Type:         analysis.Ideographic,
					PositionIncr: 1,
					Start:        0,
					End:          3,
				},
				&analysis.Token{
					Term:         []byte("ん"),
					Type:         analysis.Ideographic,
					PositionIncr: 1,
					Start:        3,
					End:          6,
				},
				&analysis.Token{
					Term:         []byte("に"),
					Type:         analysis.Ideographic,
					PositionIncr: 1,
					Start:        6,
					End:          9,
				},
				&analysis.Token{
					Term:         []byte("ち"),
					Type:         analysis.Ideographic,
					PositionIncr: 1,
					Start:        9,
					End:          12,
				},
				&analysis.Token{
					Term:         []byte("は"),
					Type:         analysis.Ideographic,
					PositionIncr: 1,
					Start:        12,
					End:          15,
				},
				&analysis.Token{
					Term:         []byte("世"),
					Type:         analysis.Ideographic,
					PositionIncr: 1,
					Start:        15,
					End:          18,
				},
				&analysis.Token{
					Term:         []byte("界"),
					Type:         analysis.Ideographic,
					PositionIncr: 1,
					Start:        18,
					End:          21,
				},
			},
			output: analysis.TokenStream{
				&analysis.Token{
					Term:         []byte("こ"),
					Type:         analysis.Single,
					PositionIncr: 1,
					Start:        0,
					End:          3,
				},
				&analysis.Token{
					Term:         []byte("こん"),
					Type:         analysis.Double,
					PositionIncr: 0,
					Start:        0,
					End:          6,
				},
				&analysis.Token{
					Term:         []byte("ん"),
					Type:         analysis.Single,
					PositionIncr: 1,
					Start:        3,
					End:          6,
				},
				&analysis.Token{
					Term:         []byte("んに"),
					Type:         analysis.Double,
					PositionIncr: 0,
					Start:        3,
					End:          9,
				},
				&analysis.Token{
					Term:         []byte("に"),
					Type:         analysis.Single,
					PositionIncr: 1,
					Start:        6,
					End:          9,
				},
				&analysis.Token{
					Term:         []byte("にち"),
					Type:         analysis.Double,
					PositionIncr: 0,
					Start:        6,
					End:          12,
				},
				&analysis.Token{
					Term:         []byte("ち"),
					Type:         analysis.Single,
					PositionIncr: 1,
					Start:        9,
					End:          12,
				},
				&analysis.Token{
					Term:         []byte("ちは"),
					Type:         analysis.Double,
					PositionIncr: 0,
					Start:        9,
					End:          15,
				},
				&analysis.Token{
					Term:         []byte("は"),
					Type:         analysis.Single,
					PositionIncr: 1,
					Start:        12,
					End:          15,
				},
				&analysis.Token{
					Term:         []byte("は世"),
					Type:         analysis.Double,
					PositionIncr: 0,
					Start:        12,
					End:          18,
				},
				&analysis.Token{
					Term:         []byte("世"),
					Type:         analysis.Single,
					PositionIncr: 1,
					Start:        15,
					End:          18,
				},
				&analysis.Token{
					Term:         []byte("世界"),
					Type:         analysis.Double,
					PositionIncr: 0,
					Start:        15,
					End:          21,
				},
				&analysis.Token{
					Term:         []byte("界"),
					Type:         analysis.Single,
					PositionIncr: 1,
					Start:        18,
					End:          21,
				},
			},
		},
		{
			outputUnigram: false,
			input: analysis.TokenStream{
				&analysis.Token{
					Term:         []byte("こ"),
					Type:         analysis.Ideographic,
					PositionIncr: 1,
					Start:        0,
					End:          3,
				},
				&analysis.Token{
					Term:         []byte("ん"),
					Type:         analysis.Ideographic,
					PositionIncr: 1,
					Start:        3,
					End:          6,
				},
				&analysis.Token{
					Term:         []byte("に"),
					Type:         analysis.Ideographic,
					PositionIncr: 1,
					Start:        6,
					End:          9,
				},
				&analysis.Token{
					Term:         []byte("ち"),
					Type:         analysis.Ideographic,
					PositionIncr: 1,
					Start:        9,
					End:          12,
				},
				&analysis.Token{
					Term:         []byte("は"),
					Type:         analysis.Ideographic,
					PositionIncr: 1,
					Start:        12,
					End:          15,
				},
				&analysis.Token{
					Term:         []byte("cat"),
					Type:         analysis.AlphaNumeric,
					PositionIncr: 1,
					Start:        12,
					End:          15,
				},
				&analysis.Token{
					Term:         []byte("世"),
					Type:         analysis.Ideographic,
					PositionIncr: 1,
					Start:        18,
					End:          21,
				},
				&analysis.Token{
					Term:         []byte("界"),
					Type:         analysis.Ideographic,
					PositionIncr: 1,
					Start:        21,
					End:          24,
				},
			},
			output: analysis.TokenStream{
				&analysis.Token{
					Term:         []byte("こん"),
					Type:         analysis.Double,
					PositionIncr: 1,
					Start:        0,
					End:          6,
				},
				&analysis.Token{
					Term:         []byte("んに"),
					Type:         analysis.Double,
					PositionIncr: 1,
					Start:        3,
					End:          9,
				},
				&analysis.Token{
					Term:         []byte("にち"),
					Type:         analysis.Double,
					PositionIncr: 1,
					Start:        6,
					End:          12,
				},
				&analysis.Token{
					Term:         []byte("ちは"),
					Type:         analysis.Double,
					PositionIncr: 1,
					Start:        9,
					End:          15,
				},
				&analysis.Token{
					Term:         []byte("cat"),
					Type:         analysis.AlphaNumeric,
					PositionIncr: 1,
					Start:        12,
					End:          15,
				},
				&analysis.Token{
					Term:         []byte("世界"),
					Type:         analysis.Double,
					PositionIncr: 1,
					Start:        18,
					End:          24,
				},
			},
		},
		{
			outputUnigram: false,
			input: analysis.TokenStream{
				&analysis.Token{
					Term:         []byte("パイプライン"),
					Type:         analysis.Ideographic,
					PositionIncr: 1,
					Start:        0,
					End:          18,
				},
			},
			output: analysis.TokenStream{
				&analysis.Token{
					Term:         []byte("パイ"),
					Type:         analysis.Double,
					PositionIncr: 1,
					Start:        0,
					End:          6,
				},
				&analysis.Token{
					Term:         []byte("イプ"),
					Type:         analysis.Double,
					PositionIncr: 1,
					Start:        3,
					End:          9,
				},
				&analysis.Token{
					Term:         []byte("プラ"),
					Type:         analysis.Double,
					PositionIncr: 1,
					Start:        6,
					End:          12,
				},
				&analysis.Token{
					Term:         []byte("ライ"),
					Type:         analysis.Double,
					PositionIncr: 1,
					Start:        9,
					End:          15,
				},
				&analysis.Token{
					Term:         []byte("イン"),
					Type:         analysis.Double,
					PositionIncr: 1,
					Start:        12,
					End:          18,
				},
			},
		},
	}

	for _, test := range tests {
		cjkBigramFilter := NewBigramFilter(test.outputUnigram)
		actual := cjkBigramFilter.Filter(test.input)
		if !reflect.DeepEqual(actual, test.output) {
			t.Errorf("expected %s, got %s", test.output, actual)
		}
	}
}
