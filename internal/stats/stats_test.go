package stats_test

import (
	"math"
	"testing"

	"github.com/Scrin/detective/internal/stats"
)

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestMedianAndMAD(t *testing.T) {
	for _, tc := range []struct {
		xs       []float64
		med, mad float64
	}{
		{[]float64{3, 1, 2}, 2, 1},
		{[]float64{4, 1, 3, 2}, 2.5, 1},
		{[]float64{5}, 5, 0},
		// One wild outlier moves neither the median nor the MAD much: that's the point of robust statistics.
		{[]float64{10, 11, 9, 10, 1000}, 10, 1},
	} {
		in := append([]float64(nil), tc.xs...)
		if got := stats.Median(tc.xs); !near(got, tc.med) {
			t.Errorf("Median(%v) = %v, want %v", tc.xs, got, tc.med)
		}
		if got := stats.MAD(tc.xs, tc.med); !near(got, tc.mad) {
			t.Errorf("MAD(%v) = %v, want %v", tc.xs, got, tc.mad)
		}
		for i := range in {
			if in[i] != tc.xs[i] {
				t.Fatalf("Median sorted its input: %v", tc.xs)
			}
		}
	}
	if !math.IsNaN(stats.Median(nil)) || !math.IsNaN(stats.MAD(nil, 0)) {
		t.Error("empty input should give NaN")
	}
}

func TestRobustZ(t *testing.T) {
	r := stats.Summarise([]float64{10, 11, 9, 10, 10})
	if r.Median != 10 || r.N != 5 {
		t.Fatalf("summary = %+v", r)
	}
	// MAD is 0 here, so the floor decides the scale.
	if got := r.Z(13, 0.5); !near(got, 6) {
		t.Errorf("Z = %v, want 6", got)
	}
	r = stats.Summarise([]float64{8, 9, 10, 11, 12})
	if got := r.Z(10+3*r.Spread, 0); !near(got, 3) {
		t.Errorf("Z = %v, want 3", got)
	}
}

func TestLinearFit(t *testing.T) {
	f := stats.LinearFit([]float64{0, 1, 2, 3}, []float64{1, 3, 5, 7})
	if !near(f.Slope, 2) || !near(f.Intercept, 1) || !near(f.R2, 1) || f.N != 4 {
		t.Errorf("fit = %+v", f)
	}
	noisy := stats.LinearFit([]float64{0, 1, 2, 3, 4, 5}, []float64{5, 1, 4, 2, 5, 1})
	if noisy.R2 > 0.2 {
		t.Errorf("noise fitted with R2 %v", noisy.R2)
	}
	flat := stats.LinearFit([]float64{0, 1, 2}, []float64{4, 4, 4})
	if flat.Slope != 0 || flat.R2 != 1 {
		t.Errorf("flat fit = %+v", flat)
	}
	if stats.LinearFit([]float64{1, 1}, []float64{1, 2}).N != 0 || stats.LinearFit([]float64{1}, []float64{1}).N != 0 {
		t.Error("degenerate input should give an empty fit")
	}
}
