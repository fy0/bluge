package similarity

import (
	"math"
	"math/rand"
	"testing"

	"github.com/fy0/bluge/search"
	segment "github.com/fy0/bluge/segment"
)

type testCollectionStats struct {
	totalDocs uint64
	fieldDocs uint64
	totalTF   uint64
}

func (s *testCollectionStats) TotalDocumentCount() uint64    { return s.totalDocs }
func (s *testCollectionStats) DocumentCount() uint64         { return s.fieldDocs }
func (s *testCollectionStats) SumTotalTermFrequency() uint64 { return s.totalTF }
func (s *testCollectionStats) Merge(segment.CollectionStats) {}

type testTermStats uint64

func TestBM25MaxRawScore(t *testing.T) {
	rng := rand.New(rand.NewSource(52))
	factor := func() float64 { return math.Ldexp(0.5+rng.Float64()/2, rng.Intn(256)-127) }
	for _, mode := range []bm25Mode{bm25Standard, bm25Bleve} {
		for i := range 5000 {
			b := newBM25ScorerMode(1, factor(), rng.Float64(), factor(), search.NewExplanation(factor(), "idf"), mode)
			b.queryWeight = factor()
			if i%2 == 0 {
				b.b = 1 // norm zero attains the saturation limit
			}
			upper, ok := b.MaxRawScore()
			if !ok || math.IsInf(upper, 0) {
				t.Fatalf("missing finite bound: %+v", b)
			}
			for _, tf := range []int{1, rng.Int() | 1, math.MaxInt} {
				for _, norm := range []uint64{0, 1, rng.Uint64(), math.MaxUint64} {
					if score := b.ScoreRawNorm(tf, norm); !(score >= 0 && score <= upper) {
						t.Fatalf("score %g exceeds %g, tf %d, norm %d, scorer %+v", score, upper, tf, norm, b)
					}
				}
			}
		}
	}
	for _, x := range []float64{math.Inf(1), math.NaN(), -1, 0x1p130} {
		b := NewBM25Scorer(1, 1, 1, 1, search.NewExplanation(1, "idf"))
		for _, param := range []*float64{&b.k1, &b.b, &b.avgDocLen, &b.weight} {
			*param = x
			if _, ok := b.MaxRawScore(); ok {
				t.Fatalf("accepted unsafe parameter: %+v", b)
			}
			*param = 1
		}
	}
	b := newBM25ScorerMode(1, 1, 1, 1, search.NewExplanation(1, "idf"), bm25Bleve)
	b.SetQueryNorm(math.SmallestNonzeroFloat64)
	if _, ok := b.MaxRawScore(); ok {
		t.Fatal("accepted a subnormal query weight")
	}
}

func (s testTermStats) DocumentFrequency() uint64 { return uint64(s) }

func TestBM25AddRawNormScores(t *testing.T) {
	var freq [64]int
	var norm [64]uint64
	var initial [64]float64
	for i := range freq {
		freq[i] = i%13 - 1
		norm[i] = uint64(i * i * 19)
		initial[i] = float64(i) / 13
	}
	norm[63] = math.MaxUint32
	initial[0], initial[63] = math.Copysign(0, -1), math.Copysign(0, -1)
	for _, sim := range []*BM25Similarity{NewBM25Similarity(), NewBleveBM25Similarity(), NewBM25SimilarityBK1(1.5, 7)} {
		for _, totalTF := range []uint64{0, 101, 8003} {
			stats := &testCollectionStats{totalDocs: 101, fieldDocs: 50, totalTF: totalTF}
			s := sim.Scorer(1.73, stats, testTermStats(17)).(*BM25Scorer)
			s.SetQueryNorm(0.83)
			for _, mask := range []uint64{0, 1 << 63, 0x93a79cf8706514ef, math.MaxUint64} {
				got, want := initial, initial
				s.AddRawNormScores(&got, mask, &freq, &norm)
				for i := range freq {
					if mask&(1<<i) != 0 {
						want[i] += s.ScoreRawNorm(freq[i], norm[i])
					}
					if math.Float64bits(got[i]) != math.Float64bits(want[i]) {
						t.Fatalf("mode %d total %d mask %x row %d: got %v want %v", sim.mode, totalTF, mask, i, got[i], want[i])
					}
				}
			}
		}
	}
}

func TestBM25SimilarityIdfMatchesBM25Formula(t *testing.T) {
	sim := NewBM25Similarity()

	const docFreq = 10
	const docCount = 100

	want := math.Log(1.0 + (float64(docCount-docFreq)+0.5)/(float64(docFreq)+0.5))
	got := sim.Idf(docFreq, docCount)

	if math.Abs(got-want) > 1e-12 {
		t.Fatalf("unexpected idf: got %v want %v", got, want)
	}
}

func TestBM25SimilarityIdfDoesNotReturnNegativeValue(t *testing.T) {
	sim := NewBM25Similarity()

	got := sim.Idf(101, 100)

	if got != 0 {
		t.Fatalf("unexpected idf: got %v want 0", got)
	}
}

func TestBM25SimilarityModes(t *testing.T) {
	stats := &testCollectionStats{totalDocs: 10, fieldDocs: 5, totalTF: 21}
	termStats := testTermStats(2)
	const boost = 1.5
	const freq = 3
	const docLen = 7

	standard := NewBM25SimilarityBK1(defaultB, defaultK1)
	standardScorer := standard.Scorer(boost, stats, termStats)
	standardScore := standardScorer.Score(freq, float64(standard.ComputeNorm(docLen)))
	idf := standard.Idf(2, 5)
	wantStandard := boost * idf * freq * (defaultK1 + 1) /
		(float64(freq) + defaultK1*(1-defaultB+defaultB*docLen/(21.0/5.0)))
	if math.Abs(standardScore-wantStandard) > 1e-12 {
		t.Fatalf("standard score: got %v want %v", standardScore, wantStandard)
	}

	bleve := NewBleveBM25Similarity()
	if got, want := bleve.AverageFieldLength(stats), 3.0; got != want {
		t.Fatalf("Bleve avgdl: got %v want %v", got, want)
	}
	bleveScorer := bleve.Scorer(boost, stats, termStats)
	tf := math.Sqrt(freq)
	bleveIDF := bleve.Idf(2, 10)
	wantBleve := bleveIDF * tf * defaultK1 /
		(tf + defaultK1*(1-defaultB+defaultB*docLen/3.0))
	if got := bleveScorer.Score(freq, float64(bleve.ComputeNorm(docLen))); math.Abs(got-wantBleve) > 1e-12 {
		t.Fatalf("Bleve score before query norm: got %v want %v", got, wantBleve)
	}
}

func TestBM25SimilarityEmptyStatsAreFinite(t *testing.T) {
	for _, sim := range []*BM25Similarity{
		NewBM25Similarity(), NewBleveBM25Similarity(),
	} {
		scorer := sim.Scorer(1, &testCollectionStats{}, testTermStats(0))
		score := scorer.Score(1, float64(sim.ComputeNorm(1)))
		if score != 0 || math.IsNaN(score) || math.IsInf(score, 0) {
			t.Fatalf("unexpected empty-stat score for mode %d: %v", sim.mode, score)
		}
	}
}
