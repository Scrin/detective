// Package stats holds the robust statistics the detectors use. Everything here is a pure function.
package stats

import (
	"math"
	"slices"
)

// MADScale turns a median absolute deviation into a standard-deviation estimate for normally distributed data.
const MADScale = 1.4826

// Median returns the median of xs, or NaN when xs is empty. xs is not modified.
func Median(xs []float64) float64 {
	n := len(xs)
	if n == 0 {
		return math.NaN()
	}
	s := slices.Clone(xs)
	slices.Sort(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

// MAD returns the median absolute deviation of xs around med.
func MAD(xs []float64, med float64) float64 {
	if len(xs) == 0 {
		return math.NaN()
	}
	d := make([]float64, len(xs))
	for i, x := range xs {
		d[i] = math.Abs(x - med)
	}
	return Median(d)
}

// Robust summarises a sample by its median and a robust spread: the MAD scaled to a standard deviation.
type Robust struct {
	Median float64
	Spread float64
	N      int
}

// Summarise returns the median and robust spread of xs.
func Summarise(xs []float64) Robust {
	med := Median(xs)
	return Robust{Median: med, Spread: MADScale * MAD(xs, med), N: len(xs)}
}

// Z returns how many spreads x is from the median. floor is the smallest spread used, so a flat baseline doesn't
// turn every small change into an enormous score.
func (r Robust) Z(x, floor float64) float64 {
	return (x - r.Median) / math.Max(r.Spread, floor)
}

// Fit is a least-squares line y = Intercept + Slope·x.
type Fit struct {
	Slope, Intercept float64
	// R2 is the coefficient of determination: 1 for a perfect line, near 0 for no linear trend.
	R2 float64
	N  int
}

// LinearFit fits a line through the points (xs[i], ys[i]). It needs at least two distinct xs; otherwise N is 0.
func LinearFit(xs, ys []float64) Fit {
	n := len(xs)
	if n < 2 || n != len(ys) {
		return Fit{}
	}
	var mx, my float64
	for i := range n {
		mx += xs[i]
		my += ys[i]
	}
	mx /= float64(n)
	my /= float64(n)
	var sxx, sxy, syy float64
	for i := range n {
		dx, dy := xs[i]-mx, ys[i]-my
		sxx += dx * dx
		sxy += dx * dy
		syy += dy * dy
	}
	if sxx == 0 {
		return Fit{}
	}
	f := Fit{Slope: sxy / sxx, N: n}
	f.Intercept = my - f.Slope*mx
	if syy == 0 {
		f.R2 = 1
	} else {
		f.R2 = sxy * sxy / (sxx * syy)
	}
	return f
}
