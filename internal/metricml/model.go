package metricml

import (
	"math"
	"math/rand/v2"
	"slices"
	"time"
)

// dims is the length of a feature vector: a smoothed first difference and its lags (Netdata's difference 1,
// smoothing 3, lag 5).
const (
	smoothN = 3
	lagN    = 5
	dims    = lagN + 1
	// history is how many consecutive values one vector needs: the differences for the newest smoothing and its lags.
	history = 1 + smoothN + lagN
)

// vec is one feature vector.
type vec [dims]float64

// features turns consecutive values xs into feature vectors, one per value from the history-th on. Each element of
// a vector is the mean of smoothN first differences; the first is the newest, the rest its lags.
func features(xs []float64) []vec {
	if len(xs) < history {
		return nil
	}
	diffs := make([]float64, len(xs)-1)
	for i := 1; i < len(xs); i++ {
		diffs[i-1] = xs[i] - xs[i-1]
	}
	smooth := make([]float64, len(diffs)-smoothN+1)
	for i := range smooth {
		var s float64
		for _, d := range diffs[i : i+smoothN] {
			s += d
		}
		smooth[i] = s / smoothN
	}
	out := make([]vec, 0, len(smooth)-lagN)
	for i := lagN; i < len(smooth); i++ {
		var v vec
		for j := range dims {
			v[j] = smooth[i-j]
		}
		out = append(out, v)
	}
	return out
}

// newest is the feature vector of the newest of history consecutive values, as features would give it, without
// allocating: scoring builds one for every sample.
func newest(xs []float64) vec {
	var diffs [history - 1]float64
	for i := range diffs {
		diffs[i] = xs[i+1] - xs[i]
	}
	var v vec
	for j := range dims {
		// The smoothing ending j differences before the newest.
		end := len(diffs) - j
		v[j] = (diffs[end-3] + diffs[end-2] + diffs[end-1]) / smoothN
	}
	return v
}

// Model is one k-means model of a series, fitted on one window of its values.
type Model struct {
	// From and To are the window it was trained on; Trained, when.
	From, To, Trained time.Time
	Centres           [2]vec
	// MinDist and MaxDist are the nearest-centre distances of its training vectors, which a score is normalised by;
	// P99Dist is their 99th percentile, for the percentile rule.
	MinDist, MaxDist, P99Dist float64
	// Lo and Hi are the window's values, for the level check; PLo and PHi, their 0.5th and 99.5th percentiles, the
	// percentile rule's range; Integer, whether they all were whole numbers.
	Lo, Hi, PLo, PHi float64
	Integer          bool
}

// Rule is how a model's bar is set. Netdata's rule is the one a series' state and training follow; the percentile
// rule is scored beside it, so replays can compare the two on real data.
type Rule int

const (
	// RuleNetdata: a k-means score of 1 is as far as the single farthest training vector, and the bit's bar of 0.99
	// nearly that; the level check's range is the window's lowest to highest value. One extreme left in training
	// raises the bar for as long as its model is in the ring.
	RuleNetdata Rule = iota
	// RuleP99: the bit's bar is the 99th percentile of the training vectors' distances, and the level check's range
	// the 0.5th to 99.5th percentile of the window's values. One extreme doesn't move it. Where at least 99% of the
	// training vectors sat at the closest distance, as with a mostly idle rate, the percentile says nothing and the
	// model falls back to Netdata's bar.
	RuleP99
)

// Rules are both rules, in order.
var Rules = []Rule{RuleNetdata, RuleP99}

func (r Rule) String() string {
	if r == RuleP99 {
		return "p99"
	}
	return "netdata"
}

// flat reports whether the model can't tell normal from unusual by shape: every training vector sat at the same
// distance, as with a constant series. It abstains from the k-means vote.
func (m *Model) flat() bool {
	return m.MaxDist-m.MinDist <= 1e-12*max(1, math.Abs(m.MaxDist))
}

// nearest is v's distance to the nearer centre.
func (m *Model) nearest(v vec) float64 { return min(dist(v, m.Centres[0]), dist(v, m.Centres[1])) }

// shapeRatio is a vector's k-means score against the rule's bar, from its distance d to the nearer centre: 1 or more
// sets the bit. Netdata's score is 0 at the closest any training vector was and 1 at the farthest, and its bar the
// threshold. A flat model abstains (ok false).
func (m *Model) shapeRatio(d, threshold float64, rule Rule) (ratio float64, ok bool) {
	if m.flat() {
		return 0, false
	}
	if rule == RuleP99 && m.P99Dist-m.MinDist > 1e-12*max(1, math.Abs(m.P99Dist)) {
		return (d - m.MinDist) / (m.P99Dist - m.MinDist), true
	}
	return (d - m.MinDist) / (m.MaxDist - m.MinDist) / threshold, true
}

// levelRatio is how far x lies outside the rule's range of the model, in units of its tolerance: 1 or more is
// outside it. The tolerance is a margin of the range's width, but at least a share of its level, and for whole
// numbers the spread of a count of that size, so a constant series' 1 → 2 isn't a huge ratio. A range of exactly 0
// has no tolerance.
func (m *Model) levelRatio(x, margin, relFloor, countK float64, rule Rule) float64 {
	lo, hi := m.Lo, m.Hi
	if rule == RuleP99 {
		lo, hi = m.PLo, m.PHi
	}
	var beyond float64
	switch {
	case x < lo:
		beyond = lo - x
	case x > hi:
		beyond = x - hi
	default:
		return 0
	}
	level := max(math.Abs(lo), math.Abs(hi))
	pad := max(margin*(hi-lo), relFloor*level)
	if m.Integer && countK > 0 {
		pad = max(pad, countK*math.Sqrt(level))
	}
	if pad <= 0 {
		return ratioCap
	}
	return min(beyond/pad, ratioCap)
}

// ratioCap caps the ratios reported, so a value off a constant series reads as very far, not infinite.
const ratioCap = 1e6

// train fits a model with k = 2 on vs, at most maxIter rounds of Lloyd's algorithm from a k-means++ start seeded by
// seed, so the same data trains the same model. It returns the centres and the training vectors' nearest-centre
// distances, smallest, largest and 99th percentile.
func train(vs []vec, maxIter int, seed uint64) (centres [2]vec, minDist, maxDist, p99Dist float64) {
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)) //nolint:gosec // seeded on purpose: the same data trains the same model; nothing secret
	centres[0] = vs[rng.IntN(len(vs))]
	// The second centre is drawn with probability by squared distance from the first.
	var total float64
	weights := make([]float64, len(vs))
	for i, v := range vs {
		d := dist(v, centres[0])
		weights[i] = d * d
		total += weights[i]
	}
	if total == 0 {
		centres[1] = centres[0]
	} else {
		r := rng.Float64() * total
		for i, w := range weights {
			if r -= w; r <= 0 {
				centres[1] = vs[i]
				break
			}
		}
	}
	assign := make([]uint8, len(vs))
	for iter := range maxIter {
		changed := false
		for i, v := range vs {
			a := uint8(0)
			if dist(v, centres[1]) < dist(v, centres[0]) {
				a = 1
			}
			if a != assign[i] {
				assign[i], changed = a, true
			}
		}
		if iter > 0 && !changed {
			break
		}
		var sums [2]vec
		var counts [2]int
		for i, v := range vs {
			for j := range dims {
				sums[assign[i]][j] += v[j]
			}
			counts[assign[i]]++
		}
		for c := range 2 {
			if counts[c] == 0 {
				continue // an empty cluster keeps its centre
			}
			for j := range dims {
				centres[c][j] = sums[c][j] / float64(counts[c])
			}
		}
	}
	ds := make([]float64, len(vs))
	for i, v := range vs {
		ds[i] = min(dist(v, centres[0]), dist(v, centres[1]))
	}
	slices.Sort(ds)
	return centres, ds[0], ds[len(ds)-1], percentile(ds, 0.99)
}

// percentile is the p-th quantile of sorted xs, the nearest rank's.
func percentile(sorted []float64, p float64) float64 {
	i := int(math.Ceil(p*float64(len(sorted)))) - 1
	return sorted[max(0, min(i, len(sorted)-1))]
}

func dist(a, b vec) float64 {
	var s float64
	for i := range dims {
		d := a[i] - b[i]
		s += d * d
	}
	return math.Sqrt(s)
}
