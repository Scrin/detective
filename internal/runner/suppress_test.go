package runner

import (
	"context"
	"maps"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/suppress"
)

// suppressRunner is notifyRunner with the suppression rules in yaml.
func suppressRunner(t *testing.T, sink *alertSink, t0 time.Time, yaml string) *Runner {
	t.Helper()
	r := notifyRunner(t, sink, t0)
	cfg, err := config.Parse([]byte("timezone: UTC\nsuppress:\n"+yaml), ".")
	if err != nil {
		t.Fatal(err)
	}
	r.rules, r.held = suppress.New(cfg.Suppress), map[string]*correlate.Suppression{}
	return r
}

// TestSuppressQuiet: a candidate a quiet rule matches is judged as usual, and its finding, which would notify,
// carries the rule and doesn't: the gate decides suppressed, and nothing reaches Alertmanager.
func TestSuppressQuiet(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)
	sink := &alertSink{}
	r := suppressRunner(t, sink, t0, "  - { name: dev-box, signal: { name: node_cpu }, entity: { host: dev1 }, action: quiet, until: 2026-12-31, reason: a sandbox }\n")
	dev := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "dev1"}, Group: inventory.Ref{Label: "job", Value: "node"}}
	c := correlate.Candidate{ID: "cpu@1", Fingerprint: "cpu", Start: t0, Title: "dev1 busy", Signals: []detect.Signal{{ID: "cpu", Detector: "deviation", Name: "node_cpu", Entity: dev, Start: t0}}}
	if skip := r.hold(ctx, c, r.suppression(c)); skip {
		t.Fatal("a quiet rule skipped triage")
	}
	r.pending[c.ID] = &pendingTriage{due: t0.Add(settleFor), first: t0, signals: 1}
	r.triage(ctx, t0.Add(3*time.Minute), []correlate.Candidate{c}, nil)
	job := <-r.work.triage
	r.work.triaged <- triaged{candidate: job.candidate, cs: &agent.Case{Candidate: c.ID, Verdict: &agent.Verdict{
		Verdict: "anomaly", Severity: "warning", Confidence: "high", Title: "dev1 at full CPU", Summary: "S.",
	}}}
	r.triage(ctx, t0.Add(4*time.Minute), []correlate.Candidate{c}, nil)
	f := r.findings[c.ID]
	if f == nil || f.Suppressed == nil || f.Suppressed.Rule != "dev-box" || f.Notified || len(sink.received()) != 0 {
		t.Fatalf("finding %+v, alerts %v: want it quieted by dev-box, not sent", f, sink.received())
	}
	if got := series(r.m.notifyDecisions); !maps.Equal(got, map[string]float64{`decision="suppressed"`: 1}) {
		t.Errorf("decisions %v, want one suppressed", got)
	}
	if got := series(r.m.suppressed); !maps.Equal(got, map[string]float64{`action="quiet",rule="dev-box"`: 1}) {
		t.Errorf("suppressed %v", got)
	}
	if m := r.marked(c); m.Suppressed == nil || m.Suppressed.Reason != "a sandbox" {
		t.Errorf("the stored candidate's mark: %+v", m.Suppressed)
	}
}

// TestSuppressSkipTriage: a candidate a skip_triage rule matches waits without triage; when a signal no rule matches
// joins it, it's triaged as usual.
func TestSuppressSkipTriage(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)
	r := suppressRunner(t, &alertSink{}, t0, "  - { name: media, template: 2150, action: skip_triage, until: 2026-12-31, reason: harmless fetches }\n")
	media := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "n1"}, Workload: inventory.Ref{Label: "container_name", Value: "media"}}
	tmpl := detect.Signal{ID: "template/rate/2150", Detector: "template", Name: "rate/2150", Entity: media, Start: t0}
	c := correlate.Candidate{ID: "media@1", Fingerprint: "media", Start: t0, Title: "media errors", Signals: []detect.Signal{tmpl}}
	if skip := r.hold(ctx, c, r.suppression(c)); !skip {
		t.Fatal("a skip_triage rule didn't skip triage")
	}
	r.triage(ctx, t0.Add(10*time.Minute), []correlate.Candidate{c}, nil)
	if len(r.pending) != 0 || len(r.work.triage) != 0 {
		t.Fatalf("triage queued for a held candidate: %v", r.pending)
	}
	// The media server's memory joins: no rule matches it, so the candidate is judged after all.
	grown := c
	grown.Signals = append(grown.Signals, detect.Signal{ID: "mem", Detector: "deviation", Name: "container_memory", Entity: media, Start: t0.Add(15 * time.Minute)})
	r.triage(ctx, t0.Add(15*time.Minute), []correlate.Candidate{grown}, nil)
	if p := r.pending[c.ID]; p == nil || r.held[c.ID] != nil {
		t.Fatalf("after a signal no rule matches joined: pending %+v, held %+v", p, r.held[c.ID])
	}
	r.triage(ctx, t0.Add(15*time.Minute+settleFor), []correlate.Candidate{grown}, nil)
	if job := <-r.work.triage; len(job.candidate.Signals) != 2 {
		t.Errorf("triaged %+v, want the grown candidate", job.candidate)
	}
	if got := series(r.m.suppressed); !maps.Equal(got, map[string]float64{`action="skip_triage",rule="media"`: 1}) {
		t.Errorf("suppressed %v", got)
	}
}
