package detect

import (
	"math"
	"time"
)

// grid holds one series' values at a fixed step, oldest first. Values are float32 so weeks of history for
// thousands of series fit in tens of megabytes; NaN marks a missing sample.
type grid struct {
	start time.Time
	step  time.Duration
	v     []float32
}

func newGrid(step time.Duration) *grid { return &grid{step: step} }

func (g *grid) index(t time.Time) int { return int(t.Sub(g.start) / g.step) }

// set records x at t, which is truncated to the step. Times before the grid's start are ignored.
func (g *grid) set(t time.Time, x float64) {
	t = t.Truncate(g.step)
	if len(g.v) == 0 {
		g.start = t
	}
	i := g.index(t)
	if i < 0 {
		return
	}
	for len(g.v) <= i {
		g.v = append(g.v, float32(math.NaN()))
	}
	g.v[i] = float32(x)
}

// each calls fn for every sample from `from` to `to` inclusive, skipping missing ones.
func (g *grid) each(from, to time.Time, fn func(t time.Time, x float64)) {
	if len(g.v) == 0 {
		return
	}
	i := max(0, g.index(from.Add(g.step-1)))
	j := min(len(g.v)-1, g.index(to))
	for ; i <= j; i++ {
		if x := g.v[i]; !math.IsNaN(float64(x)) {
			fn(g.start.Add(time.Duration(i)*g.step), float64(x))
		}
	}
}

// values returns the samples from `from` to `to` inclusive.
func (g *grid) values(from, to time.Time) []float64 {
	var out []float64
	g.each(from, to, func(_ time.Time, x float64) { out = append(out, x) })
	return out
}

// coverage is the share of steps from `from` to `to` that have a sample.
func (g *grid) coverage(from, to time.Time) float64 {
	steps := int(to.Sub(from)/g.step) + 1
	if steps <= 0 {
		return 0
	}
	n := 0
	g.each(from, to, func(time.Time, float64) { n++ })
	return float64(n) / float64(steps)
}

// trim forgets samples before t.
func (g *grid) trim(t time.Time) {
	n := g.index(t.Truncate(g.step))
	if n <= 0 {
		return
	}
	if n >= len(g.v) {
		g.v = g.v[:0]
		return
	}
	g.v = append(g.v[:0], g.v[n:]...)
	g.start = g.start.Add(time.Duration(n) * g.step)
}

// empty reports whether the grid holds no samples.
func (g *grid) empty() bool {
	for _, x := range g.v {
		if !math.IsNaN(float64(x)) {
			return false
		}
	}
	return true
}
