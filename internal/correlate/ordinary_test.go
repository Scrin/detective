package correlate_test

import (
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
)

func TestMarkOrdinary(t *testing.T) {
	const settle = 3 * time.Minute
	web := ent("a", "shop", "web")
	burst := func(id string) detect.Signal {
		s, _ := sig("deviation/"+id+"/web", web, t0, 0)
		s.Name = id
		return s
	}
	evidence := func(id string) detect.Signal {
		s := burst(id)
		s.Detector, s.JoinOnly = "metricml", true
		return s
	}
	failed := burst("container_stopped")
	failed.Detector = "health"
	critical := burst("latency")
	critical.Critical = true
	usual := detect.Precedent{Days: 5, Lasted: 10 * time.Minute, Longest: 20 * time.Minute}

	type step struct {
		after time.Duration
		join  []detect.Signal
		// precedent is the bursts' from this step on, when set.
		precedent *detect.Precedent
		outcome   string // empty: no mark
		why       string
	}
	for name, steps := range map[string][]step{
		"ordinary to its end": {
			{join: []detect.Signal{burst("latency")}, outcome: correlate.OrdinaryHeld, why: "latency (host=a/compose_project=shop/container_name=web) went as far from its usual value on 5 of the 7 days before, and stayed there for up to 20 min; now for 10 min."},
			{after: time.Hour, outcome: correlate.OrdinaryHeld},
		},
		"two bursts and two others": {
			{join: []detect.Signal{burst("latency"), burst("errors"), evidence("x"), evidence("y")}, outcome: correlate.OrdinaryHeld, why: "So did the 1 other burst"},
		},
		"too few days": {
			{join: []detect.Signal{burst("latency")}, precedent: &detect.Precedent{Days: 3, Longest: time.Hour}, outcome: correlate.OrdinaryJudged, why: "on 3 of the 7 days before; 4 are needed"},
			// Once triage has it, the rule's mind is made up.
			{after: time.Hour, precedent: &usual, outcome: correlate.OrdinaryJudged, why: "on 3 of the 7"},
		},
		"ordinary only before triage was due": {
			{join: []detect.Signal{burst("latency")}, outcome: correlate.OrdinaryHeld},
			{after: time.Minute, precedent: &detect.Precedent{Days: 2, Longest: time.Hour}, outcome: correlate.OrdinaryJudged},
		},
		"lasts longer than before": {
			{join: []detect.Signal{burst("latency")}, outcome: correlate.OrdinaryHeld},
			{after: 20 * time.Minute, precedent: &detect.Precedent{Days: 5, Lasted: 25 * time.Minute, Longest: 20 * time.Minute}, outcome: correlate.OrdinaryReleased, why: "for 25 min, and for at most 20 min in the 7 days before"},
			{after: time.Hour, precedent: &usual, outcome: correlate.OrdinaryReleased, why: "for 25 min"},
		},
		"a third other signal joins": {
			{join: []detect.Signal{burst("latency"), evidence("x"), evidence("y")}, outcome: correlate.OrdinaryHeld},
			{after: 5 * time.Minute, join: []detect.Signal{evidence("z")}, outcome: correlate.OrdinaryReleased, why: "3 other signals joined"},
		},
		"something that isn't a burst joins": {
			{join: []detect.Signal{burst("latency")}, outcome: correlate.OrdinaryHeld},
			{after: 5 * time.Minute, join: []detect.Signal{failed}, outcome: correlate.OrdinaryReleased, why: "isn't a burst: the health detector found it"},
		},
		"critical":                   {{join: []detect.Signal{critical}, outcome: correlate.OrdinaryJudged, why: "critical"}},
		"not opened by a burst":      {{join: []detect.Signal{failed}}, {after: time.Minute, join: []detect.Signal{burst("latency")}}},
		"no history to compare with": {{join: []detect.Signal{burst("latency")}, precedent: &detect.Precedent{Days: -1}, outcome: correlate.OrdinaryJudged, why: "no history"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := correlate.New(time.UTC)
			p, was := usual, ""
			for i, st := range steps {
				now := t0.Add(st.after)
				if st.precedent != nil {
					p = *st.precedent
				}
				c.Update(detect.Result{Opened: st.join}, t0)
				changed := c.MarkOrdinary(now, settle, func(detect.Signal) (detect.Precedent, bool) { return p, p.Days >= 0 })
				open := c.Open()
				if len(open) != 1 {
					t.Fatalf("step %d: %d candidates", i, len(open))
				}
				got := open[0].Ordinary
				if st.outcome == "" {
					if got != nil || len(changed) != 0 {
						t.Errorf("step %d: marked %+v, changed %d", i, got, len(changed))
					}
					continue
				}
				if got == nil || got.Outcome() != st.outcome || !strings.Contains(got.Why, st.why) {
					t.Fatalf("step %d: %+v, want %s: %s", i, got, st.outcome, st.why)
				}
				if want := was != st.outcome; (len(changed) == 1) != want {
					t.Errorf("step %d: %d changed", i, len(changed))
				}
				was = st.outcome
			}
			if o := c.Open()[0].Ordinary; o != nil && o.Outcome() == correlate.OrdinaryReleased && !o.Released.After(t0.Add(settle)) {
				t.Errorf("released at %s", o.Released)
			}
		})
	}
}
