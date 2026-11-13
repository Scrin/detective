package agent_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	pconfig "github.com/prometheus/common/config"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/redact"
	"github.com/Scrin/detective/internal/source/alertmanager"
)

// TestAlertsWithoutSilences checks that silences an Alertmanager couldn't return are reported as unread, not as
// none: a silenced problem is a watched one.
func TestAlertsWithoutSilences(t *testing.T) {
	t0 := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	silences := http.StatusServiceUnavailable
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/alerts":
			_, _ = w.Write([]byte(`[{"labels": {"alertname": "DiskFull", "host": "web1.example.com"}, "startsAt": "2026-11-06T11:00:00Z", "status": {"state": "active"}}]`))
		case "/api/v2/silences":
			if silences != http.StatusOK {
				http.Error(w, "unavailable", silences)
				return
			}
			_, _ = w.Write([]byte(`[]`))
		}
	}))
	defer srv.Close()
	ep, err := conn.New("alertmanager[0]", srv.URL, pconfig.DefaultHTTPClientConfig, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	red, err := redact.New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	b := &agent.Builder{Alertmanagers: []*alertmanager.Client{alertmanager.New(ep)}, Redact: red, Location: time.UTC}
	host := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "web1.example.com"}}
	c := correlate.Candidate{ID: "c", Start: t0, Signals: []detect.Signal{{ID: "s", Entity: host, Start: t0, Summary: "disk filling"}}}
	alerts := func() string {
		for _, it := range b.Build(t.Context(), c, nil, t0).Items {
			if it.Kind == "alerts" {
				return it.Text
			}
		}
		return ""
	}
	if got := alerts(); !strings.Contains(got, "DiskFull") || !strings.Contains(got, "silences couldn't be read") {
		t.Errorf("alerts = %q, want the alert and that silences couldn't be read", got)
	}
	silences = http.StatusOK
	if got := alerts(); strings.Contains(got, "silences couldn't") {
		t.Errorf("with silences read: %q", got)
	}
}

// TestPastFindings checks that earlier findings come with the detector that found them and their feedback.
func TestPastFindings(t *testing.T) {
	t0 := time.Date(2026, 11, 9, 7, 10, 0, 0, time.UTC)
	red, err := redact.New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var asked string
	b := &agent.Builder{Redact: red, Location: time.UTC, Past: func(_ context.Context, fp string, _ int) ([]agent.Past, error) {
		asked = fp
		return []agent.Past{{
			Start: t0.Add(-11 * time.Hour), Detector: "shift", Verdict: "anomaly", Severity: "warning", Title: "checkout p95 at 1 s",
			Feedback: "noise",
		}}, nil
	}}
	c := correlate.Candidate{ID: "c", Fingerprint: "deviation/span_latency/service=checkout", Start: t0, Signals: []detect.Signal{{ID: "s", Start: t0}}}
	var past string
	for _, it := range b.Build(t.Context(), c, nil, t0).Items {
		if it.Kind == "past" {
			past = it.Title + "\n" + it.Text
		}
	}
	want := "earlier findings for the same signal on the same thing, by any detector\n" +
		"2026-11-08 20:10, shift: anomaly, warning: checkout p95 at 1 s (feedback: noise)"
	if asked != c.Fingerprint || past != want {
		t.Errorf("asked for %q; past item\n%s\nwant\n%s", asked, past, want)
	}
}
