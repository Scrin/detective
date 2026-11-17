package runner

import (
	"log/slog"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/links"
	"github.com/Scrin/detective/internal/store"
	"github.com/Scrin/detective/internal/testutil/pgtest"
)

// TestAlertLinks checks a finding's alert links: its page in the web UI, and its primary signal in Explore, whether
// its candidate is still open, in memory, or ended, in the store.
func TestAlertLinks(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(ctx, pgtest.Store(t), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	t0 := time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)
	c := correlate.Candidate{ID: "cpu@1", Start: t0, End: t0.Add(20 * time.Minute), Signals: []detect.Signal{{
		ID: "deviation/node_cpu/host=web1.example.com", Detector: "deviation", Name: "node_cpu", Source: inventory.SourceMetrics,
		Labels: map[string]string{"host": "web1.example.com"}, Start: t0, End: t0.Add(15 * time.Minute),
		Query: "avg by (host) (rate(node_cpu_seconds_total[4m]))",
	}}}
	if err := st.SaveCandidate(ctx, c, 0, t0); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Server: config.Server{WebUI: true, ExternalURL: "https://detective.example.com/"}}
	cfg.Sources.Grafana = &config.Grafana{URL: "https://grafana.example.com", OrgID: 1, Links: &config.GrafanaLinks{
		DatasourceUIDs: map[string]string{"prometheus": "prom-uid"},
	}}
	clk := clock.NewManual(t0.Add(time.Hour))
	resolver, err := links.NewResolver(cfg, clk, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{cfg: cfg, clk: clk, st: st, links: resolver, logs: newLoggers(nil), lastSeen: map[string]correlate.Candidate{}}
	f := finding.Finding{ID: c.ID}

	got := r.alertLinks(ctx, f, clk.Now())
	if got[finding.FindingURL] != "https://detective.example.com/findings/"+f.Short() {
		t.Errorf("finding_url = %q", got[finding.FindingURL])
	}
	u, err := url.Parse(got[finding.ExploreURL])
	if err != nil || u.Host != "grafana.example.com" || !strings.Contains(u.Query().Get("panes"), `node_cpu_seconds_total{host=\"web1.example.com\"}`) {
		t.Errorf("explore_url = %q (%v): want the stored candidate's signal narrowed to its host", got[finding.ExploreURL], err)
	}
	// An open candidate's latest look, in memory, wins over the store's.
	open := c
	open.Signals = []detect.Signal{c.Signals[0]}
	open.Signals[0].Labels = map[string]string{"host": "web2.example.com"}
	r.lastSeen[c.ID] = open
	if got := r.alertLinks(ctx, f, clk.Now()); !strings.Contains(got[finding.ExploreURL], "web2.example.com") {
		t.Errorf("explore_url = %q, want the open candidate's", got[finding.ExploreURL])
	}
	// Without Grafana or an external URL, no links.
	if got := (&Runner{cfg: &config.Config{}, st: st, logs: newLoggers(nil)}).alertLinks(ctx, f, clk.Now()); len(got) != 0 {
		t.Errorf("links without Grafana or an external URL: %v", got)
	}
}
