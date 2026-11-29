package transfermatch

import (
	"math/rand"
	"testing"
	"time"

	"github.com/google/uuid"
)

type oracleLexScore struct {
	card     int
	tierSum  int64
	confSum  int64
	feeSum   int64
	deltaSum int64
}

func oracleBetter(a, b oracleLexScore) bool {
	if a.card != b.card {
		return a.card > b.card
	}
	if a.tierSum != b.tierSum {
		return a.tierSum < b.tierSum
	}
	if a.confSum != b.confSum {
		return a.confSum > b.confSum
	}
	if a.feeSum != b.feeSum {
		return a.feeSum < b.feeSum
	}
	return a.deltaSum < b.deltaSum
}

func evalOracleScore(sel []CandidateMatch) oracleLexScore {
	var o oracleLexScore
	o.card = len(sel)
	for _, p := range sel {
		o.tierSum += int64(p.Tier)
		o.confSum += int64(p.ConfidenceBps)
		o.feeSum += p.FeeMinor
		o.deltaSum += int64(p.TimeDelta.Seconds())
	}
	return o
}

// independentWeightedBruteForceOracle computes exact global optimum over
// (MaxCardinality, MinTierSum, MaxConfidenceSum, MinFeeSum, MinTimeDeltaSecSum)
// without sharing any algorithmic code with selectOptimalBipartiteMatches.
func independentWeightedBruteForceOracle(pairs []CandidateMatch) oracleLexScore {
	n := len(pairs)
	usedSrc := make(map[uuid.UUID]bool)
	usedDst := make(map[uuid.UUID]bool)
	best := oracleLexScore{card: -1}

	var dfs func(i int, cur oracleLexScore)
	dfs = func(i int, cur oracleLexScore) {
		if best.card >= 0 && cur.card+(n-i) < best.card {
			return
		}
		if i == n {
			if best.card < 0 || oracleBetter(cur, best) {
				best = cur
			}
			return
		}
		p := pairs[i]
		if !usedSrc[p.SourceTxID] && !usedDst[p.DestTxID] {
			usedSrc[p.SourceTxID] = true
			usedDst[p.DestTxID] = true
			dfs(i+1, oracleLexScore{
				card:     cur.card + 1,
				tierSum:  cur.tierSum + int64(p.Tier),
				confSum:  cur.confSum + int64(p.ConfidenceBps),
				feeSum:   cur.feeSum + p.FeeMinor,
				deltaSum: cur.deltaSum + int64(p.TimeDelta.Seconds()),
			})
			usedSrc[p.SourceTxID] = false
			usedDst[p.DestTxID] = false
		}
		dfs(i+1, cur)
	}
	dfs(0, oracleLexScore{})
	return best
}

// TestStage33_WeightedBipartiteOracleRegression verifies FINDING-3.3-001:
// exact lexicographic optimality (MaxCard, MinTierSum, MaxConfSum, MinFeeSum, MinDeltaSecSum)
// across the ordinal-corruption counterexample, all 512 exhaustive 3x3 graphs,
// 1,000 seeded random 4x4 graphs, and 200 seeded random 5x5 graphs, with permutation invariance.
func TestStage33_WeightedBipartiteOracleRegression(t *testing.T) {
	// 1. Ordinal-idx corruption counterexample (previously yielded deltaSum=3603 instead of optimal 7)
	s1, s2, s3, s4 := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	d1, d2, d3, d4 := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	pairsCE := []CandidateMatch{
		{SourceTxID: s1, DestTxID: d1, Tier: 2, ConfidenceBps: 8500, FeeMinor: 0, TimeDelta: 1 * time.Second},
		{SourceTxID: s3, DestTxID: d3, Tier: 2, ConfidenceBps: 8500, FeeMinor: 0, TimeDelta: 1500 * time.Millisecond},
		{SourceTxID: s3, DestTxID: d4, Tier: 2, ConfidenceBps: 8500, FeeMinor: 0, TimeDelta: 1600 * time.Millisecond},
		{SourceTxID: s4, DestTxID: d3, Tier: 2, ConfidenceBps: 8500, FeeMinor: 0, TimeDelta: 1700 * time.Millisecond},
		{SourceTxID: s1, DestTxID: d2, Tier: 2, ConfidenceBps: 8500, FeeMinor: 0, TimeDelta: 2 * time.Second},
		{SourceTxID: s2, DestTxID: d1, Tier: 2, ConfidenceBps: 8500, FeeMinor: 0, TimeDelta: 3 * time.Second},
		{SourceTxID: s2, DestTxID: d2, Tier: 2, ConfidenceBps: 8500, FeeMinor: 0, TimeDelta: 3600 * time.Second},
	}
	gotCE := selectOptimalBipartiteMatches(pairsCE)
	if gs, os := evalOracleScore(gotCE), independentWeightedBruteForceOracle(pairsCE); gs != os {
		t.Fatalf("FINDING-3.3-001 ordinal counterexample failed: got=%+v oracle=%+v", gs, os)
	}

	// 2. Exhaustive all 512 3x3 graphs (weighted optimality, not just cardinality!)
	left3 := []uuid.UUID{uuid.New(), uuid.New(), uuid.New()}
	right3 := []uuid.UUID{uuid.New(), uuid.New(), uuid.New()}
	for mask := 0; mask < (1 << 9); mask++ {
		var pairs []CandidateMatch
		for i := 0; i < 3; i++ {
			for j := 0; j < 3; j++ {
				if (mask & (1 << (i*3 + j))) != 0 {
					pairs = append(pairs, CandidateMatch{
						SourceTxID:    left3[i],
						DestTxID:      right3[j],
						Tier:          1 + ((i + j) % 2),
						ConfidenceBps: 8200 + ((i*3+j)%3)*300,
						FeeMinor:      int64(((i + j) % 2) * 1000),
						TimeDelta:     time.Duration((i*7+j*13+1)*10) * time.Second,
					})
				}
			}
		}
		got := selectOptimalBipartiteMatches(pairs)
		if gs, os := evalOracleScore(got), independentWeightedBruteForceOracle(pairs); gs != os {
			t.Fatalf("exhaustive 3x3 mask=%d mismatch: got=%+v oracle=%+v", mask, gs, os)
		}
	}

	// 3. 1,000 seeded random 4x4 graphs + 200 seeded random 5x5 graphs + permutation invariance
	rng := rand.New(rand.NewSource(33001))
	for _, tc := range []struct {
		name   string
		k      int
		trials int
	}{
		{"4x4", 4, 1000},
		{"5x5", 5, 200},
	} {
		left := make([]uuid.UUID, tc.k)
		right := make([]uuid.UUID, tc.k)
		for i := 0; i < tc.k; i++ {
			left[i] = uuid.New()
			right[i] = uuid.New()
		}
		for tr := 0; tr < tc.trials; tr++ {
			var pairs []CandidateMatch
			for i := 0; i < tc.k; i++ {
				for j := 0; j < tc.k; j++ {
					if rng.Intn(100) < 48 {
						tier := 1 + rng.Intn(2)
						conf := 8500
						if tier == 1 {
							conf = 9800
						} else if rng.Intn(3) == 0 {
							conf = 8200
						}
						fee := int64(0)
						if conf == 8200 {
							fee = int64((1 + rng.Intn(5)) * 1000)
						}
						pairs = append(pairs, CandidateMatch{
							SourceTxID:    left[i],
							DestTxID:      right[j],
							Tier:          tier,
							ConfidenceBps: conf,
							FeeMinor:      fee,
							TimeDelta:     time.Duration(rng.Intn(7200)) * time.Second,
						})
					}
				}
			}
			got := selectOptimalBipartiteMatches(pairs)
			seenL, seenR := make(map[uuid.UUID]bool, len(got)), make(map[uuid.UUID]bool, len(got))
			for _, m := range got {
				if seenL[m.SourceTxID] || seenR[m.DestTxID] {
					t.Fatalf("%s trial %d duplicate endpoint in output", tc.name, tr)
				}
				seenL[m.SourceTxID] = true
				seenR[m.DestTxID] = true
			}
			if gs, os := evalOracleScore(got), independentWeightedBruteForceOracle(pairs); gs != os {
				t.Fatalf("%s trial %d weighted oracle mismatch: got=%+v oracle=%+v", tc.name, tr, gs, os)
			}

			// Permutation invariance
			shuf := make([]CandidateMatch, len(pairs))
			copy(shuf, pairs)
			rng.Shuffle(len(shuf), func(a, b int) { shuf[a], shuf[b] = shuf[b], shuf[a] })
			gotShuf := selectOptimalBipartiteMatches(shuf)
			if len(got) != len(gotShuf) {
				t.Fatalf("%s trial %d permutation len mismatch", tc.name, tr)
			}
			for i := range got {
				if got[i].SourceTxID != gotShuf[i].SourceTxID || got[i].DestTxID != gotShuf[i].DestTxID {
					t.Fatalf("%s trial %d permutation output mismatch", tc.name, tr)
				}
			}
		}
	}
}
