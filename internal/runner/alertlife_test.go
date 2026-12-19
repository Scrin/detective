package runner

import (
	"context"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/source/alertmanager"
)

// judge hands the runner judgement n of candidate c at at, as the worker would, and returns the finding it holds.
func judge(t *testing.T, r *Runner, c correlate.Candidate, n int, at time.Time, verdict, severity string) *finding.Finding {
	t.Helper()
	r.pending[c.ID] = &pendingTriage{due: at, first: at, wanted: at, signals: len(c.Signals), again: n > 1, inflight: true}
	r.work.triaged <- triaged{candidate: c, judgement: n, cs: &agent.Case{Candidate: c.ID, Verdict: &agent.Verdict{
		Verdict: verdict, Severity: severity, Confidence: "high", Title: verdict + " " + severity, Summary: "S.",
	}}}
	r.triage(context.Background(), at, []correlate.Candidate{c}, nil)
	if r.findings[c.ID] == nil {
		t.Fatalf("judgement %d: no finding", n)
	}
	return r.findings[c.ID]
}

// TestAlertFollowsJudgement: a finding's alert follows its latest judgement. Notified, then judged harmless, it's
// resolved at once, and stays resolved across a restart; judged an anomaly again, it notifies again, as a new alert;
// when the finding ends, it's resolved once. In shadow mode, nothing is sent, and the finding records the same life.
func TestAlertFollowsJudgement(t *testing.T) {
	for _, shadow := range []bool{false, true} {
		t.Run(map[bool]string{false: "live", true: "shadow"}[shadow], func(t *testing.T) {
			ctx := context.Background()
			t0 := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
			sink := &alertSink{}
			r := notifyRunner(t, sink, t0)
			r.cfg.Notify.Shadow = shadow
			host := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "db1"}}
			c := correlate.Candidate{ID: "disk@1", Fingerprint: "disk", Start: t0, Title: "disk filling", Signals: []detect.Signal{{ID: "disk", Entity: host, Start: t0}}}
			sent := func(want int) [][]alertmanager.Alert {
				t.Helper()
				got := sink.received()
				if shadow {
					want = 0
				}
				if len(got) != want {
					t.Fatalf("%d posts, want %d: %+v", len(got), want, got)
				}
				return got
			}

			f := judge(t, r, c, 1, t0.Add(3*time.Minute), "anomaly", "warning")
			if f.Notified == shadow || !f.Firing() || !f.AlertStart.Equal(t0.Add(3*time.Minute)) {
				t.Fatalf("notifying: %+v", f)
			}
			sent(1)

			// Judged harmless: resolved at once, with the alert's labels and the new judgement's words.
			f = judge(t, r, c, 2, t0.Add(40*time.Minute), "expected", "info")
			if f.Firing() || !f.AlertEnd.Equal(t0.Add(40*time.Minute)) || f.AlertEndReason != finding.AlertRejudged {
				t.Fatalf("judged harmless: %+v", f)
			}
			if got := sent(2); !shadow {
				if a := got[1]; len(a) != 1 || a[0].Labels["severity"] != "warning" || !a[0].EndsAt.Equal(t0.Add(40*time.Minute)) ||
					a[0].Annotations["summary"] != "Judged again as expected, info: expected info" {
					t.Errorf("the resolve: %+v", a)
				}
			}
			r.resend(ctx, t0.Add(41*time.Minute))
			sent(2)
			// A restart takes the finding from the store, and doesn't send its alert again either.
			stored, err := r.st.FindingOf(ctx, c.ID)
			if err != nil || stored.Firing() || stored.AlertEndReason != finding.AlertRejudged {
				t.Fatalf("stored: %+v, %v", stored, err)
			}
			r.findings = map[string]*finding.Finding{c.ID: &stored}
			r.resend(ctx, t0.Add(42*time.Minute))
			sent(2)

			// Judged an anomaly again: a new alert, from this judgement, which the daily cap counts.
			f = judge(t, r, c, 3, t0.Add(80*time.Minute), "anomaly", "critical")
			if !f.Firing() || !f.AlertStart.Equal(t0.Add(80*time.Minute)) || f.AlertEndReason != "" {
				t.Fatalf("notifying again: %+v", f)
			}
			if got := sent(3); !shadow {
				if a := got[2]; len(a) != 1 || a[0].Labels["severity"] != "critical" || !a[0].EndsAt.Equal(t0.Add(80*time.Minute+time.Hour)) ||
					f.Alerted == nil || f.Alerted.Severity != "critical" || len(r.notifiedOn) != 2 {
					t.Errorf("notified again: %+v, alerted %+v, notified on %v", a, f.Alerted, r.notifiedOn)
				}
			}

			// The finding ends: resolved, once.
			r.endFinding(ctx, c.ID, t0.Add(90*time.Minute), t0.Add(91*time.Minute))
			if got := sent(4); !shadow && !got[3][0].EndsAt.Equal(t0.Add(90*time.Minute)) {
				t.Errorf("ended: %+v", got[3])
			}
			if got, want := series(r.m.alertsResolved), map[string]float64{`reason="ended"`: 1, `reason="rejudged"`: 1}; !maps.Equal(got, want) {
				t.Errorf("resolved %v, want %v", got, want)
			}
			decisions := map[string]float64{`decision="notify"`: 2, `decision="not_anomaly"`: 1}
			if shadow {
				decisions = map[string]float64{`decision="shadow"`: 2, `decision="not_anomaly"`: 1}
			}
			got := series(r.m.notifyDecisions)
			maps.DeleteFunc(got, func(_ string, v float64) bool { return v == 0 })
			if !maps.Equal(got, decisions) {
				t.Errorf("decisions %v, want %v", got, decisions)
			}
		})
	}
}

// TestNoiseEndsAlert: marking a finding noise resolves its alert at the next evaluation, saying so, and holds the
// candidate back at that severity; changed to useful, the alert fires again; judged again no more severe, it stays
// quiet; judged more severe, it notifies; judged back down, its alert is resolved for the noise. In shadow mode,
// nothing is sent, and the finding records the same life.
func TestNoiseEndsAlert(t *testing.T) {
	for _, shadow := range []bool{false, true} {
		t.Run(map[bool]string{false: "live", true: "shadow"}[shadow], func(t *testing.T) {
			ctx := context.Background()
			t0 := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
			sink := &alertSink{}
			r := notifyRunner(t, sink, t0)
			r.cfg.Notify.Shadow = shadow
			host := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "db1"}}
			c := correlate.Candidate{ID: "disk@1", Fingerprint: "disk", Start: t0, Title: "disk filling", Signals: []detect.Signal{{ID: "disk", Entity: host, Start: t0}}}
			sent := func(want int) [][]alertmanager.Alert {
				t.Helper()
				got := sink.received()
				if shadow {
					want = 0
				}
				if len(got) != want {
					t.Fatalf("%d posts, want %d: %+v", len(got), want, got)
				}
				return got
			}
			feedback := func(fb string, at time.Duration) {
				t.Helper()
				if err := r.st.SetFeedback(ctx, c.ID, fb, "", t0.Add(at)); err != nil {
					t.Fatal(err)
				}
				r.followFeedback(ctx, t0.Add(at))
			}

			f := judge(t, r, c, 1, t0.Add(3*time.Minute), "anomaly", "warning")
			r.followFeedback(ctx, t0.Add(4*time.Minute))
			if !f.Firing() || f.NoiseSeverity != "" {
				t.Fatalf("without feedback: %+v", f)
			}
			sent(1)

			// Marked noise: resolved, saying so, and held back at warning; the next evaluation changes nothing.
			feedback(finding.Noise, 10*time.Minute)
			if f.Firing() || f.AlertEndReason != finding.AlertNoise || f.NoiseSeverity != "warning" || f.NoiseJudgement != 1 {
				t.Fatalf("marked noise: %+v", f)
			}
			if got := sent(2); !shadow {
				if a := got[1]; len(a) != 1 || a[0].Labels["severity"] != "warning" || !a[0].EndsAt.Equal(t0.Add(10*time.Minute)) ||
					a[0].Annotations["summary"] != "Marked noise in Detective: anomaly warning" {
					t.Errorf("the resolve: %+v", a)
				}
			}
			r.followFeedback(ctx, t0.Add(11*time.Minute))
			sent(2)
			// A restart takes the finding from the store, which holds what the noise did.
			stored, err := r.st.FindingOf(ctx, c.ID)
			if err != nil || stored.Firing() || stored.NoiseSeverity != "warning" || stored.AlertEndReason != finding.AlertNoise {
				t.Fatalf("stored: %+v, %v", stored, err)
			}
			r.findings = map[string]*finding.Finding{c.ID: &stored}
			f = &stored
			r.followFeedback(ctx, t0.Add(12*time.Minute))
			r.resend(ctx, t0.Add(12*time.Minute))
			sent(2)

			// Changed to useful: the alert fires again, sent with the others.
			feedback(finding.Useful, 15*time.Minute)
			if !f.Firing() || f.NoiseSeverity != "" {
				t.Fatalf("noise undone: %+v", f)
			}
			r.resend(ctx, t0.Add(15*time.Minute))
			if got := sent(3); !shadow && (got[2][0].Labels["severity"] != "warning" || !got[2][0].EndsAt.After(t0.Add(15*time.Minute))) {
				t.Errorf("fired again: %+v", got[2])
			}

			// Noise after all; then judged again at warning: held back.
			feedback(finding.Noise, 20*time.Minute)
			sent(4)
			f = judge(t, r, c, 2, t0.Add(50*time.Minute), "anomaly", "warning")
			if f.Firing() || f.NoiseSeverity != "warning" || f.Feedback != "" {
				t.Fatalf("judged again at warning: %+v", f)
			}
			r.followFeedback(ctx, t0.Add(51*time.Minute)) // the new judgement has no feedback: still held
			if f.NoiseSeverity != "warning" {
				t.Fatalf("after the judgement's feedback was read: %+v", f)
			}
			sent(4)

			// More severe: it notifies. Back at warning: resolved for the noise.
			f = judge(t, r, c, 3, t0.Add(90*time.Minute), "anomaly", "critical")
			if !f.Firing() {
				t.Fatalf("judged critical: %+v", f)
			}
			sent(5)
			f = judge(t, r, c, 4, t0.Add(130*time.Minute), "anomaly", "warning")
			if f.Firing() || f.AlertEndReason != finding.AlertNoise {
				t.Fatalf("judged back at warning: %+v", f)
			}
			if got := sent(6); !shadow && (got[5][0].Labels["severity"] != "critical" || !strings.HasPrefix(got[5][0].Annotations["summary"], "Marked noise")) {
				t.Errorf("resolved for the noise: %+v", got[5])
			}

			if got := series(r.m.alertsResolved); got[`reason="noise"`] != 3 {
				t.Errorf("resolved %v, want 3 for the noise", got)
			}
			decisions := map[string]float64{`decision="notify"`: 2, `decision="noise"`: 2}
			if shadow {
				decisions = map[string]float64{`decision="shadow"`: 2, `decision="noise"`: 2}
			}
			got := series(r.m.notifyDecisions)
			maps.DeleteFunc(got, func(_ string, v float64) bool { return v == 0 })
			if !maps.Equal(got, decisions) {
				t.Errorf("decisions %v, want %v", got, decisions)
			}
		})
	}
}

// TestNoiseOnAQuietFinding: noise on a finding that never notified holds nothing back, so a judgement again that
// notifies does.
func TestNoiseOnAQuietFinding(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	sink := &alertSink{}
	r := notifyRunner(t, sink, t0)
	host := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "db1"}}
	c := correlate.Candidate{ID: "disk@1", Fingerprint: "disk", Start: t0, Title: "disk filling", Signals: []detect.Signal{{ID: "disk", Entity: host, Start: t0}}}
	f := judge(t, r, c, 1, t0.Add(3*time.Minute), "expected", "info")
	if err := r.st.SetFeedback(ctx, c.ID, finding.Noise, "", t0.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	r.followFeedback(ctx, t0.Add(5*time.Minute))
	if f.NoiseSeverity != "" || f.Alerting() {
		t.Fatalf("noise on a quiet finding: %+v", f)
	}
	if f = judge(t, r, c, 2, t0.Add(40*time.Minute), "anomaly", "warning"); !f.Firing() || len(sink.received()) != 1 {
		t.Fatalf("judged again as an anomaly: %+v, alerts %v", f, sink.received())
	}
}
