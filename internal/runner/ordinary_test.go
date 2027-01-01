package runner

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/query"
)

// bursts is a metrics store with one series, whose value triples in the half hour from each of its times.
type bursts []time.Time

func (b bursts) Range(_ context.Context, _ string, from, to time.Time, step time.Duration) ([]query.Series, error) {
	s := query.Series{Labels: map[string]string{"host": "web1"}}
	for t := from; !t.After(to); t = t.Add(step) {
		v := 100.0
		for _, at := range b {
			if !t.Before(at) && t.Before(at.Add(30*time.Minute)) {
				v = 300
			}
		}
		s.Points = append(s.Points, query.Point{T: t, V: v})
	}
	return []query.Series{s}, nil
}

// TestOrdinaryBursts runs the loop over a burst like those of most days before, at another hour each: with the trial
// rule on, its candidate says the rule would hold it back, and it goes to triage all the same.
func TestOrdinaryBursts(t *testing.T) {
	t0 := time.Date(2026, 11, 20, 14, 0, 0, 0, time.UTC)
	source := bursts{t0}
	for d := 1; d <= 5; d++ {
		source = append(source, t0.AddDate(0, 0, -d).Add(-time.Duration(d)*time.Hour))
	}
	for _, mode := range []string{config.OrdinaryMark, config.OrdinaryOff} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			r, _, clk, st := annotationRunner(t, t0)
			r.cfg.Detect.OrdinaryBursts = mode
			mapping := inventory.NewMapping(config.Entities{Preset: "compose"})
			r.engine = detect.New(r.set, detect.Sources{Metrics: source}, mapping, []config.Signal{{
				Name: "load", PromQL: "load", Detectors: []string{config.DetectorDeviation}, Direction: config.DirectionBoth, Limit: 1,
			}}, nil)
			r.work, r.held, r.capped = newWorker(), map[string]*correlate.Suppression{}, map[string]int{}
			triaged, id := 0, ""
			for now := t0; now.Before(t0.Add(75 * time.Minute)); now = now.Add(time.Minute) {
				clk.Set(now.Add(time.Minute))
				r.tick(ctx, now.Add(-time.Minute), now)
				select {
				case job := <-r.work.triage:
					triaged, id = triaged+1, job.candidate.ID
				default:
				}
			}
			if triaged != 1 || len(r.corr.Open()) != 0 {
				t.Fatalf("triaged %d times, %d candidates open", triaged, len(r.corr.Open()))
			}
			c, err := st.Candidate(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			counted := series(r.m.ordinary)
			if mode == config.OrdinaryOff {
				if c.Ordinary != nil || len(counted) != 0 {
					t.Errorf("marked while off: %+v, counted %v", c.Ordinary, counted)
				}
				return
			}
			if o := c.Ordinary; o == nil || !o.Held || !strings.HasPrefix(o.Why, "load (host=web1) went as far from its usual value on 5 of the 7 days before") {
				t.Errorf("mark = %+v", o)
			}
			if len(counted) != 1 || counted[`outcome="`+correlate.OrdinaryHeld+`"`] != 1 {
				t.Errorf("counted %v", counted)
			}
		})
	}
}
