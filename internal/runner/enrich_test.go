package runner

import (
	"bytes"
	"context"
	"maps"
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
	f.Enrichments = r.findings[c.ID].Enrichments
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
