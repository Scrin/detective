package finding_test

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	pconfig "github.com/prometheus/common/config"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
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
	a := n.Alert(f, now)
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
	if a := n.Alert(f, now.Add(time.Minute)); !a.EndsAt.Equal(now) {
		t.Errorf("a resolved finding ends at %s, want %s", a.EndsAt, now)
	}
	if !maps.Equal(n.Alert(f, now).Labels, a.Labels) {
		t.Error("labels changed between updates")
	}
}

func TestNotifiable(t *testing.T) {
	f := sample()
	if !f.Notifiable(config.SeverityWarning) {
		t.Error("a confident warning anomaly isn't notifiable at warning")
	}
	if f.Notifiable(config.SeverityCritical) {
		t.Error("a warning is notifiable at critical")
	}
	f.Verdict.Confidence = "low"
	if f.Notifiable(config.SeverityInfo) {
		t.Error("a low-confidence finding is notifiable")
	}
	f.Verdict.Confidence, f.Verdict.Verdict = "high", "expected"
	if f.Notifiable(config.SeverityInfo) {
		t.Error("an expected finding is notifiable")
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
	client := func(url string) *alertmanager.Client {
		ep, err := conn.New("alertmanager", url, pconfig.DefaultHTTPClientConfig, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		return alertmanager.New(ep)
	}
	n := finding.NewNotifier([]*alertmanager.Client{client(down.URL), client(ok.URL)}, config.NotifyAlertmanager{})
	if err := n.Send(context.Background(), []alertmanager.Alert{n.Alert(sample(), time.Now())}); err != nil {
		t.Fatalf("one Alertmanager took the alerts, yet: %v", err)
	}
	if len(got) != 1 || got[0].Labels["alertname"] != "DetectiveFinding" {
		t.Errorf("received %+v", got)
	}
	n = finding.NewNotifier([]*alertmanager.Client{client(down.URL)}, config.NotifyAlertmanager{})
	if err := n.Send(context.Background(), []alertmanager.Alert{n.Alert(sample(), time.Now())}); err == nil {
		t.Error("no Alertmanager took the alerts, yet no error")
	}
}
