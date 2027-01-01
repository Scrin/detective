package detect

import (
	"math"
	"strings"
	"time"

	"github.com/Scrin/detective/internal/config"
)

const (
	// PrecedentDays is how many days before a burst its series is compared with.
	PrecedentDays = 7
	// PrecedentHeight is the share of a burst's distance from its usual value an earlier one must reach to be as high.
	PrecedentHeight = 0.8
	// precedentGap is how long before a burst its days before end: a value on its way up to it is no earlier burst.
	precedentGap = time.Hour
)

// Precedent is how a burst, a value that deviates or shifts from its usual one, compares with what its own series did in
// the days before it, at any time of day. The baseline compares a value with the same time of day only, so a burst that
// comes most days at another hour deviates each time.
type Precedent struct {
	// Days is on how many of the PrecedentDays days before the series went at least PrecedentHeight as far from the
	// burst's usual value, the same way. A day is 24 hours counted back from the burst's start.
	Days int
	// Lasted is the longest the series has stayed that far at a stretch since the burst began, and Longest in the days
	// before it. Both are measured on the baselines' history, so to its step; a burst that fell between two of its
	// samples lasted 0.
	Lasted, Longest time.Duration
}

// Precedent compares signal s, as it stands at now, with its series' history in memory. It's false for a signal that's
// no burst, and for one whose series isn't in memory or is at its usual value.
func (e *Engine) Precedent(s Signal, now time.Time) (Precedent, bool) {
	if !Burst(s) {
		return Precedent{}, false
	}
	key := strings.TrimPrefix(s.ID, s.Detector+"/"+s.Name+"/")
	for _, w := range e.watches {
		if w.sig.Name != s.Name {
			continue
		}
		if x, ok := w.series[key]; ok {
			return x.hist.precedent(s, now)
		}
	}
	return Precedent{}, false
}

// Burst reports whether s is a value that went past its usual one, by the deviation or the shift detector, rather than
// something that's a problem whatever the days before looked like, such as a failed check.
func Burst(s Signal) bool {
	return s.Detector == config.DetectorDeviation || s.Detector == config.DetectorShift
}

func (g *grid) precedent(s Signal, now time.Time) (Precedent, bool) {
	far := s.Value - s.Baseline
	if far == 0 || math.IsNaN(far) || math.IsInf(far, 0) {
		return Precedent{}, false
	}
	// reaches is whether the value at t is as far from the usual one as the burst went, on the same side.
	reaches := func(t time.Time) bool {
		i := g.index(t)
		return i >= 0 && i < len(g.v) && (float64(g.v[i])-s.Baseline)/far >= PrecedentHeight // never so for NaN
	}
	var p Precedent
	end := now
	if !s.Active() {
		end = s.End
	}
	var run time.Duration
	for t := s.Start.Truncate(g.step); !t.After(end); t = t.Add(g.step) {
		if run += g.step; !reaches(t) {
			run = 0
		}
		p.Lasted = max(p.Lasted, run)
	}
	const day = 24 * time.Hour
	var days [PrecedentDays]bool
	run = 0
	for t := s.Start.Add(-PrecedentDays * day).Truncate(g.step).Add(g.step); t.Before(s.Start.Add(-precedentGap)); t = t.Add(g.step) {
		if run += g.step; !reaches(t) {
			run = 0
			continue
		}
		p.Longest = max(p.Longest, run)
		days[min(int(s.Start.Sub(t)/day), PrecedentDays-1)] = true
	}
	for _, d := range days {
		if d {
			p.Days++
		}
	}
	return p, true
}
