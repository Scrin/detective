package runner

import (
	"context"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/config"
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

// TestRecheck: an alert that has fired notify.alertmanager.rejudge_after since its finding's last judgement has the
// finding judged again, without new signals, sealed or not; judged harmless, the alert is resolved, saying so, and
// the finding isn't checked again; still worth notifying, it's checked again a day later. Rechecks don't count
// towards the limit on judging again, and an alert marked noise isn't checked. In shadow mode, the alert that would
// be firing is checked the same way.
func TestRecheck(t *testing.T) {
	for _, shadow := range []bool{false, true} {
		t.Run(map[bool]string{false: "live", true: "shadow"}[shadow], func(t *testing.T) {
			ctx := context.Background()
			t0 := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
			sink := &alertSink{}
			r := notifyRunner(t, sink, t0)
			r.cfg.Notify.Shadow = shadow
			host := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "db1"}}
			c := correlate.Candidate{ID: "disk@1", Fingerprint: "disk", Start: t0, Title: "disk filling", Signals: []detect.Signal{{ID: "disk", Entity: host, Start: t0}}}
			// step runs the loop's triage at at, and returns the job it handed the worker, if any.
			step := func(at time.Duration) *triageJob {
				t.Helper()
				r.triage(ctx, t0.Add(at), []correlate.Candidate{c}, nil)
				select {
				case job := <-r.work.triage:
					return &job
				default:
					return nil
				}
			}
			answer := func(job *triageJob, at time.Duration, verdict, severity string) *finding.Finding {
				t.Helper()
				r.work.triaged <- triaged{candidate: job.candidate, judgement: job.judgement, cs: &agent.Case{
					Candidate: c.ID, Verdict: &agent.Verdict{Verdict: verdict, Severity: severity, Confidence: "high", Title: verdict + " " + severity, Summary: "S."},
				}}
				step(at)
				return r.findings[c.ID]
			}

			// Four judgements, all notifying: the candidate's last judgement by growth.
			var f *finding.Finding
			for n := 1; n <= maxJudgements; n++ {
				f = judge(t, r, c, n, t0.Add(time.Duration(n)*time.Hour), "anomaly", "warning")
			}
			last := t0.Add(maxJudgements * time.Hour)
			if !f.Firing() || f.CountedJudgements() != maxJudgements {
				t.Fatalf("after %d judgements: %+v", maxJudgements, f)
			}
			if job := step(maxJudgements*time.Hour + 23*time.Hour); job != nil {
				t.Fatalf("checked before a day: %+v", job)
			}

			// A day after: checked, without new signals; still worth notifying, the alert stays.
			job := step(maxJudgements*time.Hour + 24*time.Hour)
			if job == nil || job.again == nil || !job.again.Recheck || len(job.again.Added) != 0 || job.judgement != maxJudgements+1 ||
				!job.again.Since.Equal(last) {
				t.Fatalf("the recheck: %+v %+v", job, job.again)
			}
			if job := step(maxJudgements*time.Hour + 25*time.Hour); job != nil {
				t.Fatalf("a second recheck while the first is out: %+v", job)
			}
			f = answer(job, maxJudgements*time.Hour+25*time.Hour, "anomaly", "warning")
			if !f.Firing() || !f.Recheck || f.Rechecks != 1 || f.CountedJudgements() != maxJudgements || f.Judgements() != maxJudgements+1 {
				t.Fatalf("still notifying: %+v", f)
			}
			posts := len(sink.received())

			// Growth is still held back by the limit, rechecks aside.
			c.Signals = append(c.Signals, detect.Signal{ID: "inodes", Entity: host, Start: t0.Add(30 * time.Hour)})
			if job := step(30 * time.Hour); job != nil || r.pending[c.ID] != nil {
				t.Fatalf("growth judged past the limit: %+v", job)
			}

			// A day after the recheck: checked again, now with the signal that joined; harmless, so resolved.
			job = step(maxJudgements*time.Hour + 49*time.Hour)
			if job == nil || !job.again.Recheck || len(job.again.Added) != 1 || job.judgement != maxJudgements+2 {
				t.Fatalf("the second recheck: %+v", job)
			}
			f = answer(job, maxJudgements*time.Hour+50*time.Hour, "expected", "info")
			if f.Firing() || f.AlertEndReason != finding.AlertRechecked || f.Rechecks != 2 {
				t.Fatalf("judged harmless: %+v", f)
			}
			if got := sink.received(); !shadow {
				if len(got) != posts+1 || got[posts][0].Annotations["summary"] != "Checked again as expected, info: expected info" {
					t.Errorf("the resolve: %+v", got[posts:])
				}
			} else if len(got) != 0 {
				t.Errorf("sent in shadow mode: %+v", got)
			}
			if job := step(maxJudgements*time.Hour + 80*time.Hour); job != nil {
				t.Fatalf("a resolved alert checked: %+v", job)
			}
			if got := series(r.m.alertsResolved); got[`reason="rechecked"`] != 1 {
				t.Errorf("resolved %v", got)
			}
			if got := series(r.m.judgements); got[`kind="recheck",prompt="none",verdict="anomaly",would_notify="true"`] != 1 ||
				got[`kind="recheck",prompt="none",verdict="expected",would_notify="false"`] != 1 {
				t.Errorf("judgements %v", got)
			}
		})
	}
}

// TestRecheckSkips: no recheck for an alert marked noise, nor with the check turned off.
func TestRecheckSkips(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	r := notifyRunner(t, &alertSink{}, t0)
	host := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "db1"}}
	c := correlate.Candidate{ID: "disk@1", Fingerprint: "disk", Start: t0, Title: "disk filling", Signals: []detect.Signal{{ID: "disk", Entity: host, Start: t0}}}
	judge(t, r, c, 1, t0.Add(3*time.Minute), "anomaly", "warning")
	r.cfg.Notify.Alertmanager.RejudgeAfter = 0
	r.triage(ctx, t0.Add(48*time.Hour), []correlate.Candidate{c}, nil)
	if r.pending[c.ID] != nil {
		t.Fatalf("checked with the check off: %+v", r.pending[c.ID])
	}
	r.cfg.Notify.Alertmanager.RejudgeAfter = config.Default().Notify.Alertmanager.RejudgeAfter
	if err := r.st.SetFeedback(ctx, c.ID, finding.Noise, "", t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	r.followFeedback(ctx, t0.Add(time.Hour))
	r.triage(ctx, t0.Add(48*time.Hour), []correlate.Candidate{c}, nil)
	if r.pending[c.ID] != nil {
		t.Fatalf("an alert marked noise checked: %+v", r.pending[c.ID])
	}
}

// TestCapFreed: findings the daily cap held back notify once it has room, the most severe first, then the longest
// held, each saying it was sent late; one marked noise meanwhile doesn't; and the store holds when each notified, for
// a restart's cap.
func TestCapFreed(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	sink := &alertSink{}
	r := notifyRunner(t, sink, t0)
	r.cfg.Notify.Alertmanager.MaxPerDay = 1
	host := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "db1"}}
	cand := func(id string) correlate.Candidate {
		return correlate.Candidate{ID: id + "@1", Fingerprint: id, Start: t0, Title: id, Signals: []detect.Signal{{ID: id, Entity: host, Start: t0}}}
	}
	judge(t, r, cand("disk"), 1, t0, "anomaly", "warning")
	cpu := judge(t, r, cand("cpu"), 1, t0.Add(time.Hour), "anomaly", "warning")
	oom := judge(t, r, cand("oom"), 1, t0.Add(2*time.Hour), "anomaly", "critical")
	swap := judge(t, r, cand("swap"), 1, t0.Add(2*time.Hour), "anomaly", "warning")
	if len(sink.received()) != 1 || !cpu.HeldByCap() || !oom.HeldByCap() || !swap.HeldByCap() || cpu.Notified {
		t.Fatalf("held back: cpu %+v, oom %+v, alerts %d", cpu, oom, len(sink.received()))
	}
	if err := r.st.SetFeedback(ctx, swap.ID, finding.Noise, "", t0.Add(3*time.Hour)); err != nil {
		t.Fatal(err)
	}
	r.followFeedback(ctx, t0.Add(3*time.Hour))
	if !swap.HeldForNoise() {
		t.Fatalf("a held-back finding marked noise: %+v", swap)
	}
	r.sendCapped(ctx, t0.Add(23*time.Hour))
	if len(sink.received()) != 1 {
		t.Fatalf("sent with the cap full: %v", sink.received()[1:])
	}

	// A day after the first notification, room for one: the critical goes first, saying how late it is.
	r.sendCapped(ctx, t0.Add(24*time.Hour+time.Minute))
	got := sink.received()
	want := "S. Sent late: notify.alertmanager.max_per_day held it back for 22h1m."
	if len(got) != 2 || got[1][0].Labels["finding"] != oom.Short() || got[1][0].Annotations["description"] != want ||
		!oom.Firing() || oom.HeldByCap() || !cpu.HeldByCap() {
		t.Fatalf("room for one: alerts %+v, oom %+v", got[1:], oom)
	}
	if stored, err := r.st.FindingOf(ctx, oom.ID); err != nil || !stored.Notified || stored.HeldByCap() {
		t.Errorf("stored: %+v, %v", stored, err)
	}
	// Sent again, it still says so.
	r.resend(ctx, t0.Add(24*time.Hour+2*time.Minute))
	if got := sink.received(); len(got) != 3 || len(got[2]) != 2 {
		t.Fatalf("resent: %+v", got[2:])
	} else {
		for _, a := range got[2] {
			if a.Labels["finding"] == oom.Short() && a.Annotations["description"] != want {
				t.Errorf("resent: %q, want %q", a.Annotations["description"], want)
			}
		}
	}

	// A day after that, the warning; the one marked noise never.
	r.sendCapped(ctx, t0.Add(48*time.Hour+2*time.Minute))
	if got := sink.received(); len(got) != 4 || got[3][0].Labels["finding"] != cpu.Short() || !cpu.Firing() {
		t.Fatalf("room for the warning: %+v", got[3:])
	}
	r.sendCapped(ctx, t0.Add(72*time.Hour+3*time.Minute))
	if len(sink.received()) != 4 || swap.Firing() {
		t.Fatalf("the one marked noise sent: %+v", sink.received()[4:])
	}
	if got := series(r.m.notifyDecisions); got[`decision="cap_freed"`] != 2 || got[`decision="daily_cap"`] != 3 {
		t.Errorf("decisions %v", got)
	}

	// A restart counts the last day's notifications from the store: the warning's, at a cap of one.
	since, err := r.st.NotifiedSince(ctx, t0.Add(48*time.Hour+3*time.Minute-24*time.Hour))
	if err != nil || len(since) != 1 || !since[0].Equal(t0.Add(48*time.Hour+2*time.Minute)) {
		t.Fatalf("notified since: %v, %v; want the warning's", since, err)
	}
	r.notifiedOn = since
	if r.withinDailyLimit(t0.Add(48*time.Hour + 3*time.Minute)) {
		t.Error("a restart freed the cap")
	}
}
