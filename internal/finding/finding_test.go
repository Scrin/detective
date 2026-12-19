package finding_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	pconfig "github.com/prometheus/common/config"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/source/alertmanager"
)

func sample() finding.Finding {
	return finding.Finding{
		ID: "saturation/node_disk_space/host=web1@1", Start: time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC),
		Entity: map[string]string{"host": "web1"},
		Verdict: agent.Verdict{
			Verdict: "anomaly", Severity: "warning", Confidence: "high", Title: "Disk <on> web1 filling",
			Summary: "The root disk is 91% full.", Causes: []agent.Cause{{Text: "Backups pile up in /var/backups"}},
		},
	}
}

func TestAlert(t *testing.T) {
	n := finding.NewNotifier(nil, config.NotifyAlertmanager{
		SeverityLabels: map[config.Severity]string{config.SeverityWarning: "P2"}, ExtraLabels: map[string]string{"team": "ops"},
	})
	f := sample()
	now := f.Start.Add(time.Hour)
	a := n.Alert(t.Context(), f, now)
	want := map[string]string{"alertname": "DetectiveFinding", "severity": "P2", "host": "web1", "team": "ops", "finding": f.Short()}
	if len(a.Labels) != len(want) {
		t.Errorf("labels = %v, want %v", a.Labels, want)
	}
	for k, v := range want {
		if a.Labels[k] != v {
			t.Errorf("label %s = %q, want %q", k, a.Labels[k], v)
		}
	}
	if a.Annotations["summary"] != "Disk on web1 filling" || !strings.Contains(a.Annotations["description"], "Probable cause: Backups") {
		t.Errorf("annotations = %v", a.Annotations)
	}
	if !a.EndsAt.After(now) {
		t.Errorf("an open finding ends at %s, want after %s so it keeps firing", a.EndsAt, now)
	}
	f.End = now
	if a := n.Alert(t.Context(), f, now.Add(time.Minute)); !a.EndsAt.Equal(now) {
		t.Errorf("a resolved finding ends at %s, want %s", a.EndsAt, now)
	}
	if !maps.Equal(n.Alert(t.Context(), f, now).Labels, a.Labels) {
		t.Error("labels changed between updates")
	}
}

// TestResolved: an alert resolved while its finding goes on keeps the labels of the verdict it carried, ends now, and
// says in its text why: the judgement again, the triage of an untriaged alert, the suppression rule, or the noise.
func TestResolved(t *testing.T) {
	n := finding.NewNotifier(nil, config.NotifyAlertmanager{})
	f := sample()
	carried := f.Verdict
	f.Notified, f.Alerted = true, &carried
	f.Verdict = agent.Verdict{Verdict: "expected", Severity: "info", Confidence: "high", Title: "Backups rotate at noon", Summary: "They always do."}
	now := f.Start.Add(time.Hour)
	a := n.Resolved(t.Context(), f, now, finding.AlertRejudged)
	if a.Labels["severity"] != "warning" || !a.EndsAt.Equal(now) || a.Annotations["summary"] != "Judged again as expected, info: Backups rotate at noon" ||
		a.Annotations["description"] != "Judged again as expected, info. They always do." {
		t.Errorf("resolved = %+v", a)
	}
	for _, c := range []struct {
		name   string
		change func(f *finding.Finding)
		want   string
	}{
		{"untriaged", func(f *finding.Finding) { f.Alerted.Verdict = finding.VerdictUntriaged }, "Triaged as expected, info: "},
		{"low confidence", func(f *finding.Finding) { f.Verdict.Verdict, f.Verdict.Confidence = "anomaly", "low" }, "Judged again as anomaly, info, of low confidence: "},
		{"suppressed", func(f *finding.Finding) { f.Suppressed = &correlate.Suppression{Rule: "backups", Action: "quiet"} }, "Quieted by the suppression rule backups: "},
	} {
		g := f
		v := *f.Alerted
		g.Alerted = &v
		c.change(&g)
		if got := n.Resolved(t.Context(), g, now, finding.AlertRejudged).Annotations["summary"]; !strings.HasPrefix(got, c.want) {
			t.Errorf("%s: summary %q, want it to start %q", c.name, got, c.want)
		}
	}
	f = sample()
	f.Notified, f.NoiseSeverity = true, "warning"
	if a := n.Resolved(t.Context(), f, now, finding.AlertNoise); a.Annotations["summary"] != "Marked noise in Detective: Disk on web1 filling" ||
		!strings.HasPrefix(a.Annotations["description"], "Marked noise in Detective: it notifies again only if judged more severe than warning. The root") {
		t.Errorf("resolved for the noise: %+v", a.Annotations)
	}
}

// TestHeldForNoise: marked noise at a severity, a candidate is held back at it and below, and notifies above.
func TestHeldForNoise(t *testing.T) {
	for _, c := range []struct {
		noise, severity string
		want            bool
	}{
		{"", "critical", false},
		{"warning", "info", true},
		{"warning", "warning", true},
		{"warning", "critical", false},
		{"critical", "critical", true},
	} {
		f := finding.Finding{NoiseSeverity: c.noise, Verdict: agent.Verdict{Severity: c.severity}}
		if got := f.HeldForNoise(); got != c.want {
			t.Errorf("noise at %q, judged %s: held %v, want %v", c.noise, c.severity, got, c.want)
		}
	}
}

// TestFiring: an alert fires from its notification, or in shadow mode the one that would have been, until it's
// resolved early or its finding ends.
func TestFiring(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name string
		f    finding.Finding
		want bool
	}{
		{"never notified", finding.Finding{}, false},
		{"notified", finding.Finding{Notified: true, AlertStart: now}, true},
		{"notified before the start was kept", finding.Finding{Notified: true}, true},
		{"would have, in shadow mode", finding.Finding{AlertStart: now}, true},
		{"resolved early", finding.Finding{Notified: true, AlertStart: now, AlertEnd: now, AlertEndReason: finding.AlertRejudged}, false},
		{"ended", finding.Finding{Notified: true, AlertStart: now, End: now}, false},
	} {
		if got := c.f.Firing(); got != c.want {
			t.Errorf("%s: firing %v, want %v", c.name, got, c.want)
		}
	}
}

// TestEnrichment: an enrichment is an alert of its own, DetectiveEnrichment, with its alerts' shared labels, the rule's
// name, the finding and the configured severity, none of which extra_labels can change; its text is the finding's,
// saying so when Detective notified first, or the judgement's note on that alert when it has one; it keeps firing
// until its alerts end.
func TestEnrichment(t *testing.T) {
	n := finding.NewNotifier(nil, config.NotifyAlertmanager{
		SeverityLabels: map[config.Severity]string{config.SeverityInfo: "P3"},
		ExtraLabels:    map[string]string{"team": "ops", "alert": "not this"},
	})
	f := sample()
	now := f.Start.Add(time.Hour)
	e := finding.Enrichment{Alert: "DiskFull", Labels: map[string]string{"host": "web1", "mountpoint": "/var"}, Start: f.Start, Judgement: 1}
	a := n.Enrichment(t.Context(), f, e, config.SeverityInfo, now)
	want := map[string]string{
		"alertname": "DetectiveEnrichment", "alert": "DiskFull", "finding": f.Short(), "severity": "P3", "host": "web1", "mountpoint": "/var", "team": "ops",
	}
	if !maps.Equal(a.Labels, want) {
		t.Errorf("labels = %v, want %v", a.Labels, want)
	}
	if a.Annotations["summary"] != "Disk on web1 filling" || a.Annotations["verdict"] != "anomaly" || a.Annotations["confidence"] == "" ||
		strings.Contains(a.Annotations["description"], "notified this before") || !a.EndsAt.After(now) || !a.StartsAt.Equal(f.Start) {
		t.Errorf("alert = %+v", a)
	}
	f.Notified = true
	e.Before, e.End = true, now
	a = n.Enrichment(t.Context(), f, e, config.SeverityInfo, now.Add(time.Minute))
	if d := a.Annotations["description"]; !strings.HasPrefix(d, "Detective notified this before the alert, as finding "+f.Short()) ||
		!strings.HasSuffix(d, "Judged before this alert joined.") || !a.EndsAt.Equal(now) {
		t.Errorf("notified first, judged before, resolved: %+v", a)
	}

	// A judgement that says what's behind this alert leads with that, the whole candidate after it; another alert's
	// note changes nothing.
	f.Notified, e.Before, e.End = false, false, time.Time{}
	f.Verdict.Alerts = []agent.AlertNote{
		{Alert: "Other", Text: "Not this one."},
		{Alert: "DiskFull", Text: "Logs of a debug flag filled /var within the hour."},
	}
	a = n.Enrichment(t.Context(), f, e, config.SeverityInfo, now)
	if s, d := a.Annotations["summary"], a.Annotations["description"]; s != "Logs of a debug flag filled /var within the hour." ||
		!strings.HasPrefix(d, s+" The whole candidate: Disk on web1 filling.") || strings.Contains(d, "Not this one") {
		t.Errorf("with a note: summary %q, description %q", s, d)
	}
}

func TestNotifiable(t *testing.T) {
	f := sample()
	if !f.Notifiable(config.SeverityWarning) || f.Unnotifiable(config.SeverityWarning) != "" {
		t.Error("a confident warning anomaly isn't notifiable at warning")
	}
	if f.Notifiable(config.SeverityCritical) || f.Unnotifiable(config.SeverityCritical) != finding.BelowMinSeverity {
		t.Error("a warning is notifiable at critical, or not for the right reason")
	}
	f.Verdict.Confidence = "low"
	if f.Notifiable(config.SeverityInfo) || f.Unnotifiable(config.SeverityInfo) != finding.LowConfidence {
		t.Error("a low-confidence finding is notifiable, or not for the right reason")
	}
	f.Verdict.Confidence, f.Verdict.Verdict = "high", "expected"
	if f.Notifiable(config.SeverityInfo) || f.Unnotifiable(config.SeverityInfo) != finding.NotAnomaly {
		t.Error("an expected finding is notifiable, or not for the right reason")
	}
}

func TestSendToEveryAlertmanager(t *testing.T) {
	var got []alertmanager.Alert
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v2/alerts" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
	}))
	defer ok.Close()
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	defer down.Close()
	client := func(i int, url string) *alertmanager.Client {
		ep, err := conn.New(conn.AlertmanagerName(i), url, pconfig.DefaultHTTPClientConfig, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		return alertmanager.New(ep)
	}
	n := finding.NewNotifier([]*alertmanager.Client{client(0, down.URL), client(1, ok.URL)}, config.NotifyAlertmanager{})
	var posted []string
	n.Posted = func(am string, err error) { posted = append(posted, fmt.Sprint(am, " ", err == nil)) }
	if err := n.Send(context.Background(), []alertmanager.Alert{n.Alert(t.Context(), sample(), time.Now())}); err != nil {
		t.Fatalf("one Alertmanager took the alerts, yet: %v", err)
	}
	if want := []string{"alertmanager[0] false", "alertmanager[1] true"}; !slices.Equal(posted, want) {
		t.Errorf("posted %q, want %q", posted, want)
	}
	if len(got) != 1 || got[0].Labels["alertname"] != "DetectiveFinding" {
		t.Errorf("received %+v", got)
	}
	n = finding.NewNotifier([]*alertmanager.Client{client(0, down.URL)}, config.NotifyAlertmanager{})
	if err := n.Send(context.Background(), []alertmanager.Alert{n.Alert(t.Context(), sample(), time.Now())}); err == nil {
		t.Error("no Alertmanager took the alerts, yet no error")
	}
}

// TestAlertLinks checks that the links hook's annotations are added, empty ones left out, and that the finding's
// page is also the alert's generatorURL.
func TestAlertLinks(t *testing.T) {
	n := finding.NewNotifier(nil, config.NotifyAlertmanager{})
	n.Links = func(_ context.Context, f finding.Finding, _ time.Time) map[string]string {
		return map[string]string{
			finding.FindingURL: "https://detective.example.com/findings/" + f.Short(),
			finding.ExploreURL: "",
		}
	}
	f := sample()
	a := n.Alert(t.Context(), f, f.Start)
	if want := "https://detective.example.com/findings/" + f.Short(); a.Annotations[finding.FindingURL] != want || a.GeneratorURL != want {
		t.Errorf("finding_url %q, generatorURL %q, want %q", a.Annotations[finding.FindingURL], a.GeneratorURL, want)
	}
	if _, ok := a.Annotations[finding.ExploreURL]; ok {
		t.Error("an empty explore_url was added")
	}
}
