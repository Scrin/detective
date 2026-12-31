package runner

import (
	"bytes"
	"context"
	"maps"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/alerts"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/source/alertmanager"
)

var db1 = inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "db1"}}

func alertSignal(mountpoint string, start time.Time) detect.Signal {
	ls := map[string]string{"alertname": "DiskFull", "host": "db1", "severity": "critical", "mountpoint": mountpoint}
	return detect.Signal{
		ID: alerts.DetectorName + "/DiskFull/" + alerts.Fingerprint(ls), Detector: alerts.DetectorName, Name: "DiskFull",
		Entity: db1, Labels: ls, Start: start, Summary: "the alert DiskFull is firing",
	}
}

// judged is the finding of c's judgement number n, which saw every signal it has now.
func judged(c correlate.Candidate, n int, at time.Time, title string) *finding.Finding {
	f := finding.New(c, &agent.Case{Candidate: c.ID, Verdict: &agent.Verdict{
		Verdict: "anomaly", Severity: "warning", Confidence: "high", Title: title, Summary: "The disk filled.",
	}})
	f.Judgement, f.JudgedAt, f.Signals = n, at, finding.SignalIDs(c)
	return &f
}

func enrichmentsIn(posts [][]alertmanager.Alert) []alertmanager.Alert {
	var out []alertmanager.Alert
	for _, p := range posts {
		for _, a := range p {
			if a.Labels["alertname"] == alerts.EnrichmentAlertName {
				out = append(out, a)
			}
		}
	}
	return out
}

// TestEnrichments: a candidate holding an alert sends no DetectiveFinding of its own; its judgement goes out as an
// enrichment beside the alert's rule, once, kept firing by the resends; another alert of the rule joining waits for
// the judgement that sees it, then updates it; and it's resolved when the alerts end.
func TestEnrichments(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	sink := &alertSink{}
	r := notifyRunner(t, sink, t0)
	r.alerts = &alertsState{}
	disk := detect.Signal{ID: "saturation/disk/db1", Detector: "saturation", Name: "node_disk_space", Entity: db1, Start: t0}
	r.corr.Update(detect.Result{Opened: []detect.Signal{disk, alertSignal("/var", t0.Add(time.Minute))}}, t0.Add(time.Minute))
	c := r.corr.Open()[0]
	f := judged(c, 1, t0.Add(5*time.Minute), "Backups filled /var on db1")
	r.findings[c.ID] = f

	r.notify(ctx, f, t0.Add(5*time.Minute))
	if len(sink.received()) != 0 || f.Notified {
		t.Fatalf("a candidate with an alert notified on its own: %v", sink.received())
	}
	r.enrich(ctx, t0.Add(5*time.Minute), r.corr.Open())
	got := enrichmentsIn(sink.received())
	want := map[string]string{"alertname": "DetectiveEnrichment", "alert": "DiskFull", "finding": f.Short(), "severity": "info", "host": "db1", "mountpoint": "/var"}
	if len(got) != 1 || !maps.Equal(got[0].Labels, want) || got[0].Annotations["summary"] != "Backups filled /var on db1" {
		t.Fatalf("enrichments: %+v", got)
	}
	if e := f.Enrichment("DiskFull"); e == nil || e.Status != finding.EnrichmentSent || e.Judgement != 1 {
		t.Errorf("recorded: %+v", f.Enrichments)
	}
	r.enrich(ctx, t0.Add(6*time.Minute), r.corr.Open())
	if n := len(enrichmentsIn(sink.received())); n != 1 {
		t.Errorf("sent again unchanged: %d", n)
	}
	r.resend(ctx, t0.Add(7*time.Minute))
	if n := len(enrichmentsIn(sink.received())); n != 2 {
		t.Errorf("not resent: %d", n)
	}

	// Another alert of the rule joins: no update until a judgement sees it.
	r.corr.Update(detect.Result{Opened: []detect.Signal{alertSignal("/home", t0.Add(8*time.Minute))}}, t0.Add(8*time.Minute))
	c = r.corr.Open()[0]
	r.enrich(ctx, t0.Add(8*time.Minute), r.corr.Open())
	if n := len(enrichmentsIn(sink.received())); n != 2 {
		t.Errorf("updated before the judgement that sees the new alert: %d", n)
	}
	f = judged(c, 2, t0.Add(12*time.Minute), "Backups filled /var and /home on db1")
	f.CarryAlert(*r.findings[c.ID])
	r.findings[c.ID] = f
	r.enrich(ctx, t0.Add(12*time.Minute), r.corr.Open())
	got = enrichmentsIn(sink.received())
	if last := got[len(got)-1]; len(got) != 3 || last.Labels["mountpoint"] != "" || last.Annotations["summary"] != "Backups filled /var and /home on db1" {
		t.Errorf("updated: %+v", last)
	}

	// Both alerts end: the enrichment is resolved at the last one's end, and no longer resent.
	var ended []detect.Signal
	for _, s := range r.corr.Open()[0].Signals {
		if s.Detector == alerts.DetectorName {
			s.End = t0.Add(20 * time.Minute)
			ended = append(ended, s)
		}
	}
	r.corr.Update(detect.Result{Closed: ended}, t0.Add(20*time.Minute))
	r.enrich(ctx, t0.Add(21*time.Minute), r.corr.Open())
	got = enrichmentsIn(sink.received())
	if last := got[len(got)-1]; len(got) != 4 || !last.EndsAt.Equal(t0.Add(20*time.Minute)) {
		t.Errorf("resolved: %+v", last)
	}
	before := len(enrichmentsIn(sink.received()))
	r.resend(ctx, t0.Add(22*time.Minute))
	if n := len(enrichmentsIn(sink.received())); n != before {
		t.Errorf("resent after it was resolved: %d", n-before)
	}
}

// TestEnrichmentAcrossJudgements: a later judgement updates the enrichment an earlier one sent, rather than sending a
// new one that counts against max_per_day; one whose alert has ended has nothing more to say, until the alert fires
// again; one the cap held back gets another chance; and notify.shadow holds for one sent before it was set.
func TestEnrichmentAcrossJudgements(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	sink := &alertSink{}
	r := notifyRunner(t, sink, t0)
	r.alerts = &alertsState{}
	r.cfg.Alerts.Enrichment.MaxPerDay = 1
	alert := alertSignal("/var", t0)
	r.corr.Update(detect.Result{Opened: []detect.Signal{alert}}, t0)
	id := r.corr.Open()[0].ID
	n := 0
	// judge takes up another judgement of the candidate, as the loop does, and brings its enrichment up to date.
	judge := func(at time.Time) {
		t.Helper()
		n++
		c := r.corr.Open()[0]
		if err := r.st.SaveCandidate(ctx, c, 0, at); err != nil {
			t.Fatal(err)
		}
		r.pending[id] = &pendingTriage{due: at, first: at, wanted: at, inflight: true, again: n > 1}
		r.work.triaged <- triaged{candidate: c, judgement: n, cs: &agent.Case{Candidate: id, Verdict: &agent.Verdict{
			Verdict: "expected", Severity: "info", Confidence: "high", Title: "judgement " + strconv.Itoa(n), Summary: "S.",
		}}}
		r.triage(ctx, at, r.corr.Open(), nil)
		if f := r.findings[id]; f == nil || f.Judgement != n {
			t.Fatalf("judgement %d not taken up: %+v", n, f)
		}
		r.enrich(ctx, at, r.corr.Open())
	}
	last := func() alertmanager.Alert {
		got := enrichmentsIn(sink.received())
		return got[len(got)-1]
	}
	check := func(when string, posts int, results map[string]float64) {
		t.Helper()
		if got := len(enrichmentsIn(sink.received())); got != posts {
			t.Errorf("%s: sent to Alertmanager %d times, want %d", when, got, posts)
		}
		for result, want := range results {
			if got := counter(t, r.m.enrichments.WithLabelValues(result)); got != want {
				t.Errorf("%s: %v counted %s, want %v", when, got, result, want)
			}
		}
	}

	judge(t0.Add(5 * time.Minute))
	check("first judgement", 1, map[string]float64{"sent": 1})
	judge(t0.Add(40 * time.Minute))
	check("second judgement", 2, map[string]float64{"sent": 1, "updated": 1, "daily_cap": 0})
	if len(r.enrichedOn) != 1 || last().Annotations["summary"] != "judgement 2" {
		t.Errorf("second judgement: %d count against the cap, want 1; it says %q", len(r.enrichedOn), last().Annotations["summary"])
	}

	// The alert ends: its enrichment is resolved, and the next judgement doesn't send it again.
	ended := alert
	ended.End = t0.Add(50 * time.Minute)
	r.corr.Update(detect.Result{Closed: []detect.Signal{ended}}, ended.End)
	r.enrich(ctx, ended.End, r.corr.Open())
	check("ended", 3, map[string]float64{"resolved": 1})
	judge(t0.Add(75 * time.Minute))
	check("judged after it ended", 3, map[string]float64{"sent": 1, "updated": 1, "resolved": 1})
	if e := r.findings[id].Enrichment("DiskFull"); e == nil || !e.End.Equal(ended.End) || e.SentAt.IsZero() {
		t.Errorf("judged after it ended: recorded %+v, want its end kept", r.findings[id].Enrichments)
	}

	// It fires again on the same candidate: so does its enrichment, still the one that counted.
	at := t0.Add(78 * time.Minute)
	again := alertSignal("/var", at)
	r.corr.Update(detect.Result{Opened: []detect.Signal{again}}, at)
	r.enrich(ctx, at, r.corr.Open())
	check("fires again", 4, map[string]float64{"sent": 1, "updated": 2})
	if !last().EndsAt.After(at) || len(r.enrichedOn) != 1 {
		t.Errorf("fires again: ends at %v, %d against the cap; want it firing, 1", last().EndsAt, len(r.enrichedOn))
	}

	// Held back by the cap, it goes at a later judgement once there's room.
	e := r.findings[id].Enrichment("DiskFull")
	e.Status, e.SentAt = finding.EnrichmentCapped, time.Time{}
	r.enrich(ctx, at.Add(time.Minute), r.corr.Open())
	check("held back, the same judgement", 4, nil)
	r.cfg.Alerts.Enrichment.MaxPerDay = 2
	judge(t0.Add(110 * time.Minute))
	check("held back, a later judgement", 5, map[string]float64{"sent": 2})

	// Under shadow mode, set since, a later judgement isn't sent, and it's kept once for all the judgements after; out
	// of it again, the next one is sent as new.
	r.cfg.Notify.Shadow = true
	judge(t0.Add(145 * time.Minute))
	judge(t0.Add(180 * time.Minute))
	check("shadow mode", 5, map[string]float64{"shadow": 1, "updated": 2})
	r.cfg.Notify.Shadow, r.cfg.Alerts.Enrichment.MaxPerDay = false, 0
	judge(t0.Add(215 * time.Minute))
	check("out of shadow mode", 6, map[string]float64{"sent": 3})
}

// TestEnrichmentLimits: under notify.shadow an enrichment is kept and not sent; beyond max_per_day a new one isn't
// sent; a candidate with no judgement left sends its last one, saying it came before the alert; and a candidate that
// ends resolves the enrichments it sent.
func TestEnrichmentLimits(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	sink := &alertSink{}
	r := notifyRunner(t, sink, t0)
	r.alerts = &alertsState{}
	r.cfg.Alerts.Enrichment.MaxPerDay = 1
	open := func(host string, at time.Time) (correlate.Candidate, *finding.Finding) {
		ent := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: host}}
		s := detect.Signal{
			ID: "alert/A/" + host, Detector: alerts.DetectorName, Name: "A", Entity: ent,
			Labels: map[string]string{"alertname": "A", "host": host}, Start: at,
		}
		r.corr.Update(detect.Result{Opened: []detect.Signal{s}}, at)
		for _, c := range r.corr.Open() {
			if c.Signals[0].ID == s.ID {
				f := judged(c, 1, at, "on "+host)
				r.findings[c.ID] = f
				return c, f
			}
		}
		t.Fatalf("no candidate for %s", host)
		return correlate.Candidate{}, nil
	}

	// Under shadow mode it's kept, and the log says so as it's kept and as it ends, the only trace outside its finding.
	var buf bytes.Buffer
	log, _, err := logging.New(logging.Options{Writer: &buf, Levels: logging.Levels{Level: logging.LevelInfo}})
	if err != nil {
		t.Fatal(err)
	}
	r.logs = newLoggers(log)
	r.cfg.Notify.Shadow = true
	cs, fs := open("shadowed", t0)
	r.enrich(ctx, t0, r.corr.Open())
	if e := fs.Enrichment("A"); e == nil || e.Status != finding.EnrichmentShadow || len(sink.received()) != 0 {
		t.Errorf("shadow: %+v, sent %d", fs.Enrichments, len(sink.received()))
	}
	r.endFinding(ctx, cs.ID, t0.Add(30*time.Minute), t0.Add(31*time.Minute))
	for _, want := range []string{`"msg":"enrichment kept"`, `"msg":"enrichment ended"`} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("shadow: no %s in the log:\n%s", want, buf.String())
		}
	}
	if e := fs.Enrichment("A"); e.End.IsZero() || len(sink.received()) != 0 {
		t.Errorf("shadow, ended: %+v, sent %d", fs.Enrichments, len(sink.received()))
	}
	r.logs = newLoggers(nil)
	r.cfg.Notify.Shadow = false

	c1, f1 := open("h1", t0.Add(time.Hour))
	_, f2 := open("h2", t0.Add(time.Hour))
	r.enrich(ctx, t0.Add(time.Hour), r.corr.Open())
	if f1.Enrichment("A").Status != finding.EnrichmentSent || f2.Enrichment("A").Status != finding.EnrichmentCapped {
		t.Errorf("cap: %+v, %+v", f1.Enrichments, f2.Enrichments)
	}

	// A judgement short of the alert, and none left: the last one goes, saying so.
	r.cfg.Alerts.Enrichment.MaxPerDay = 0
	_, f3 := open("h3", t0.Add(2*time.Hour))
	f3.Signals, f3.Judgement = nil, maxJudgements
	r.enrich(ctx, t0.Add(2*time.Hour), r.corr.Open())
	if e := f3.Enrichment("A"); e == nil || !e.Before || e.Status != finding.EnrichmentSent {
		t.Errorf("no judgement left: %+v", f3.Enrichments)
	}
	got := enrichmentsIn(sink.received())
	if d := got[len(got)-1].Annotations["description"]; d == "" || d[len(d)-len("Judged before this alert joined."):] != "Judged before this alert joined." {
		t.Errorf("description: %q", d)
	}

	// The candidate ends while its alert still fires, as when folded into another: its enrichment is resolved.
	r.endFinding(ctx, c1.ID, t0.Add(3*time.Hour), t0.Add(3*time.Hour))
	got = enrichmentsIn(sink.received())
	if last := got[len(got)-1]; last.Labels["host"] != "h1" || !last.EndsAt.Equal(t0.Add(3*time.Hour)) {
		t.Errorf("ended with its candidate: %+v", last)
	}
}

// TestAlertJudgedSoon: an alert that joins a judged candidate is judged after the usual settle, not after
// rejudgeEvery, as someone is waiting on it.
func TestAlertJudgedSoon(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	r := notifyRunner(t, &alertSink{}, t0)
	disk := detect.Signal{ID: "saturation/disk/db1", Detector: "saturation", Name: "node_disk_space", Entity: db1, Start: t0}
	r.corr.Update(detect.Result{Opened: []detect.Signal{disk}}, t0)
	r.findings[r.corr.Open()[0].ID] = judged(r.corr.Open()[0], 1, t0.Add(5*time.Minute), "disk")
	r.corr.Update(detect.Result{Opened: []detect.Signal{alertSignal("/var", t0.Add(6*time.Minute))}}, t0.Add(6*time.Minute))
	now := t0.Add(6 * time.Minute)
	r.watchGrowth(ctx, now, r.corr.Open())
	p := r.pending[r.corr.Open()[0].ID]
	if p == nil || !p.again || !p.due.Equal(now.Add(settleFor)) {
		t.Errorf("pending: %+v, want due %s", p, now.Add(settleFor))
	}
}

// TestMinorAlertDoesNotMute: an alert less severe than the judgement, or one whose severity can't be read, doesn't
// stand in for the finding's own alert, which goes as it would without it, beside the enrichment.
func TestMinorAlertDoesNotMute(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, alertSeverity, verdictSeverity string
		finding                              bool
	}{
		{"a warning alert on a critical judgement", "warning", "critical", true},
		{"an alert whose severity can't be read", "page", "warning", true},
		{"a critical alert on a warning judgement", "critical", "warning", false},
		{"an alert as severe, in the severity_labels vocabulary", "P2", "warning", false},
	} {
		sink := &alertSink{}
		r := notifyRunner(t, sink, t0)
		r.alerts = &alertsState{}
		r.cfg.Notify.Alertmanager.SeverityLabels = map[config.Severity]string{config.SeverityWarning: "P2"}
		a := alertSignal("/var", t0.Add(time.Minute))
		a.Labels["severity"] = tc.alertSeverity
		disk := detect.Signal{ID: "saturation/disk/db1", Detector: "saturation", Name: "node_disk_space", Entity: db1, Start: t0}
		r.corr.Update(detect.Result{Opened: []detect.Signal{disk, a}}, t0.Add(time.Minute))
		c := r.corr.Open()[0]
		f := judged(c, 1, t0.Add(5*time.Minute), "db1's disk is full")
		f.Verdict.Severity = tc.verdictSeverity
		r.findings[c.ID] = f
		r.notify(ctx, f, t0.Add(5*time.Minute))
		r.enrich(ctx, t0.Add(5*time.Minute), r.corr.Open())
		var findings, enrichments int
		for _, p := range sink.received() {
			for _, x := range p {
				switch x.Labels["alertname"] {
				case alerts.FindingAlertName:
					findings++
				case alerts.EnrichmentAlertName:
					enrichments++
				}
			}
		}
		if got := findings == 1; got != tc.finding || enrichments != 1 {
			t.Errorf("%s: %d DetectiveFinding, %d DetectiveEnrichment; want the finding's own: %v", tc.name, findings, enrichments, tc.finding)
		}
	}
}
