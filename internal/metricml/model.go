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

// vec32 is a model's centre: float32, as it's saved, so a restored model scores as it did before; a centre is a mean
// of smoothed differences, and its seven figures are far finer than anything a score turns on.
type vec32 [dims]float32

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

// Model is one k-means model of a series, fitted on one window of its values: 104 bytes, kept by value in its
// series' ring. Its centres and distances are float32, as they're saved; its range float64, which raw values, such
// as bytes free at 10^12, are compared with.
type Model struct {
	// from and to are the window it was trained on, in seconds since the epoch; it was trained at to.
	from, to int64
	Centres  [2]vec32
	// MinDist and MaxDist are the nearest-centre distances of its training vectors, which a score is normalised by.
	MinDist, MaxDist float32
	// Lo and Hi are the window's values, for the level check; Integer, whether they all were whole numbers.
	Lo, Hi float64
	// trim is the trimmed rule's bar and range, kept only where that rule is scored (replays); without it, the
	// trimmed rule is Netdata's.
	trim    *trimmed
	Integer bool
}

// trimmed is a model's bar and range under the trimmed rule: the farthest training distance left after leaving out
// the farthest of them (trimDistance), and the range left after leaving out the extreme values (trimRange).
type trimmed struct {
	dist   float32
	lo, hi float64
}

// From is the start of the window the model was trained on.
func (m *Model) From() time.Time { return time.Unix(m.from, 0).UTC() }

// To is the end of the window the model was trained on, when it was trained.
func (m *Model) To() time.Time { return time.Unix(m.to, 0).UTC() }

// trimRange is the range the trimmed rule checks levels against.
func (m *Model) trimRange() (lo, hi float64) {
	if m.trim == nil {
		return m.Lo, m.Hi
	}
	return m.trim.lo, m.trim.hi
}

// Rule is how a model's bar is set. Netdata's rule is the one a series' state and training follow; the trimmed rule
// is scored beside it, so replays can compare the two on real data.
type Rule int

const (
	// RuleNetdata: a k-means score of 1 is as far as the single farthest training vector, and the bit's bar of 0.99
	// nearly that; the level check's range is the window's lowest to highest value. One extreme left in training
	// raises the bar for as long as its model is in the ring.
	RuleNetdata Rule = iota
	// RuleTrimmed: the bit's bar leaves out the training vectors' farthest distances, and the level check's range the
	// window's extreme values, so one spike learned in training doesn't raise the bar: a one-sample spike shows in
	// spikeVectors vectors, more than 1% of a 6-hour window at a minute's step. Where most of the training vectors sat
	// at the closest distance, as with a mostly idle rate, the trimmed bar says nothing and the model falls back to
	// Netdata's.
	RuleTrimmed
)

// Rules are both rules, in order.
var Rules = []Rule{RuleNetdata, RuleTrimmed}

func (r Rule) String() string {
	if r == RuleTrimmed {
		return "trimmed"
	}
	return "netdata"
}

// flat reports whether the model can't tell normal from unusual by shape: every training vector sat at the same
// distance, as with a constant series. It abstains from the k-means vote.
func (m *Model) flat() bool {
	lo, hi := float64(m.MinDist), float64(m.MaxDist)
	return hi-lo <= 1e-12*max(1, math.Abs(hi))
}

// nearest is v's distance to the nearer centre.
func (m *Model) nearest(v vec) float64 {
	return min(dist32(v, &m.Centres[0]), dist32(v, &m.Centres[1]))
}

// shapeRatio is a vector's k-means score against the rule's bar, from its distance d to the nearer centre: 1 or more
// sets the bit. Netdata's score is 0 at the closest any training vector was and 1 at the farthest, and its bar the
// threshold. A flat model, as of a constant window, has no scale to score by: it votes normal for a vector like its
// training's and abstains (ok false) for any other, leaving changes of a constant series to the level check. So an
// older model of a series that has since gone constant can't call the constant values unusual on its own.
func (m *Model) shapeRatio(d, threshold float64, rule Rule) (ratio float64, ok bool) {
	lo, hi := float64(m.MinDist), float64(m.MaxDist)
	if m.flat() {
		return 0, d <= hi+1e-12*max(1, hi)
	}
	if rule == RuleTrimmed && m.trim != nil {
		if td := float64(m.trim.dist); td-lo > 1e-12*max(1, math.Abs(td)) {
			return (d - lo) / (td - lo), true
		}
	}
	return (d - lo) / (hi - lo) / threshold, true
}

// levelRatio is how far x lies outside the rule's range of the model, in units of its tolerance: 1 or more is
// outside it. The tolerance is a margin of the range's width, but at least a share of its level, and for whole
// numbers the spread of a count of that size, so a constant series' 1 → 2 isn't a huge ratio. A range of exactly 0
// has no tolerance. With above, only a value above the range counts.
func (m *Model) levelRatio(x, margin, relFloor, countK float64, rule Rule, above bool) float64 {
	lo, hi := m.Lo, m.Hi
	if rule == RuleTrimmed {
		lo, hi = m.trimRange()
	}
	var beyond float64
	switch {
	case x < lo && !above:
		beyond = lo - x
	case x > hi:
		beyond = x - hi
	default:
		return 0
	}
	pad := m.levelPad(lo, hi, margin, relFloor, countK)
	if pad <= 0 {
		return ratioCap
	}
	return min(beyond/pad, ratioCap)
}

// levelPad is the tolerance levelRatio allows around the range lo to hi: a value counts as outside the range only
// this far beyond it.
func (m *Model) levelPad(lo, hi, margin, relFloor, countK float64) float64 {
	level := max(math.Abs(lo), math.Abs(hi))
	pad := max(margin*(hi-lo), relFloor*level)
	if m.Integer && countK > 0 {
		pad = max(pad, countK*math.Sqrt(level))
	}
	return pad
}

// ratioCap caps the ratios reported, so a value off a constant series reads as very far, not infinite.
const ratioCap = 1e6

// train fits a model with k = 2 on vs, at most maxIter rounds of Lloyd's algorithm from a k-means++ start seeded by
// seed, so the same data trains the same model. It returns the centres and the training vectors' nearest-centre
// distances, smallest, largest and trimmed (trimDistance).
func train(vs []vec, maxIter int, seed uint64) (centres [2]vec, minDist, maxDist, trimDist float64) {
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
	return centres, ds[0], ds[len(ds)-1], trimDistance(ds)
}

// spikeVectors is how many feature vectors one sample's spike shows in: its rise and fall are each smoothed over
// smoothN differences, and the lags carry them lagN vectors further.
const spikeVectors = smoothN + lagN + 1

// trimDistance is the trimmed rule's bar among sorted distances: the farthest left after leaving out the farthest 1%,
// and at least spikeVectors of them, so one spike can't set it.
func trimDistance(sorted []float64) float64 {
	k := max(len(sorted)/100, spikeVectors)
	return sorted[max(len(sorted)-1-k, 0)]
}

// trimRange is the trimmed rule's range of sorted values: it leaves out the lowest and highest 0.5%, and at least one
// value at each end.
func trimRange(sorted []float64) (lo, hi float64) {
	n := len(sorted)
	k := min(max(n/200, 1), (n-1)/2)
	return sorted[k], sorted[n-1-k]
}

func dist(a, b vec) float64 {
	var s float64
	for i := range dims {
		d := a[i] - b[i]
		s += d * d
	}
	return math.Sqrt(s)
}

// dist32 is dist to a model's centre, in float64.
func dist32(a vec, b *vec32) float64 {
	var s float64
	for i := range dims {
		d := a[i] - float64(b[i])
		s += d * d
	}
	return math.Sqrt(s)
}
