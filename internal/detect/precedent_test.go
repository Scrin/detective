package detect_test

import (
	"testing"
	"time"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/detect"
)

// A burst is compared with its series' days before at any hour, which its baseline, at the same time of day, doesn't do.
func TestPrecedent(t *testing.T) {
	type burst struct {
		daysAgo int
		at      time.Duration // after midnight
		lasts   time.Duration
		times   float64
	}
	earlier := []burst{ // five of the seven days before, each at another hour
		{1, 3 * time.Hour, 20 * time.Minute, 3},
		{2, 8 * time.Hour, 20 * time.Minute, 3},
		{4, 19 * time.Hour, 45 * time.Minute, 3},
		{5, 6 * time.Hour, 20 * time.Minute, 3},
		{6, 10 * time.Hour, 20 * time.Minute, 3},
	}
	for name, tc := range map[string]struct {
		today           burst
		earlier         []burst
		days            int
		lasted, longest time.Duration // to a history step either way
	}{
		"as most days":           {today: burst{0, 14 * time.Hour, 30 * time.Minute, 3}, earlier: earlier, days: 5, lasted: 30 * time.Minute, longest: 45 * time.Minute},
		"longer than before":     {today: burst{0, 14 * time.Hour, 2 * time.Hour, 3}, earlier: earlier, days: 5, lasted: 2 * time.Hour, longest: 45 * time.Minute},
		"higher than before":     {today: burst{0, 14 * time.Hour, 30 * time.Minute, 6}, earlier: earlier, lasted: 30 * time.Minute},
		"never before":           {today: burst{0, 14 * time.Hour, 30 * time.Minute, 3}, lasted: 30 * time.Minute},
		"a dip, rises before it": {today: burst{0, 14 * time.Hour, 30 * time.Minute, 0.1}, earlier: earlier, lasted: 30 * time.Minute},
		"in the hour before only": {
			today: burst{0, 14 * time.Hour, 30 * time.Minute, 3}, earlier: []burst{{0, 13*time.Hour + 10*time.Minute, 10 * time.Minute, 3}}, lasted: 30 * time.Minute,
		},
	} {
		t.Run(name, func(t *testing.T) {
			bursts := append([]burst{tc.today}, tc.earlier...)
			src := synth{"load": {{labels: hostA, f: func(at time.Time) (float64, bool) {
				v := 100 + 4*noise(at)
				for _, b := range bursts {
					if from := day.AddDate(0, 0, -b.daysAgo).Add(b.at); !at.Before(from) && at.Before(from.Add(b.lasts)) {
						v *= b.times
					}
				}
				return v, true
			}}}}
			end := day.Add(18 * time.Hour)
			res, e := run(t, src, []config.Signal{signal("load", config.DetectorDeviation)}, day, end)
			if len(res.Closed) == 0 {
				t.Fatal("the burst made no signal")
			}
			s := res.Closed[len(res.Closed)-1]
			p, ok := e.Precedent(s, end)
			if !ok || p.Days != tc.days {
				t.Errorf("precedent = %+v, %v; want %d days", p, ok, tc.days)
			}
			near := func(got, want time.Duration) bool { return (got - want).Abs() <= 5*time.Minute }
			if !near(p.Lasted, tc.lasted) || !near(p.Longest, tc.longest) {
				t.Errorf("lasted %s and at most %s before, want %s and %s", p.Lasted, p.Longest, tc.lasted, tc.longest)
			}
			// While it goes on, it has lasted until now.
			open := s
			open.End = time.Time{}
			if p, _ := e.Precedent(open, s.Start.Add(10*time.Minute)); !near(p.Lasted, 10*time.Minute) {
				t.Errorf("ten minutes in, it lasted %s", p.Lasted)
			}
			for _, other := range []detect.Signal{
				{ID: "health/load/host=a,job=node", Detector: config.DetectorHealth, Name: "load", Value: 1, Start: s.Start},
				{ID: "deviation/load/host=b,job=node", Detector: config.DetectorDeviation, Name: "load", Value: 1, Start: s.Start},
				{ID: s.ID, Detector: s.Detector, Name: s.Name, Value: 5, Baseline: 5, Start: s.Start},
			} {
				if p, ok := e.Precedent(other, end); ok {
					t.Errorf("%s: value %g has precedent %+v", other.ID, other.Value, p)
				}
			}
		})
	}
}
