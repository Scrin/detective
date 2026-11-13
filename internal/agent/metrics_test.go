package agent_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/llm"
	"github.com/Scrin/detective/internal/query"
)

// hypervisor is a metrics source with a hypervisor's per-guest metrics, which records what list_metrics asks it.
type hypervisor struct {
	asked [][]string
}

func (*hypervisor) Range(context.Context, string, time.Time, time.Time, time.Duration) ([]query.Series, error) {
	return nil, nil
}

var guests = []string{"qemu/101", "qemu/102", "qemu/104", "qemu/105", "qemu/107"}

func (h *hypervisor) Names(_ context.Context, matchers []string, _, _ time.Time) ([]string, error) {
	h.asked = append(h.asked, matchers)
	if strings.Contains(matchers[0], "nothing") {
		return nil, nil
	}
	return []string{"pve_cpu_usage_ratio", "pve_disk_written_bytes_total", "pve_up"}, nil
}

func (h *hypervisor) SeriesLabels(_ context.Context, matchers []string, _, _ time.Time) ([]map[string]string, bool, error) {
	h.asked = append(h.asked, matchers)
	var out []map[string]string
	for _, n := range []string{"pve_cpu_usage_ratio", "pve_disk_written_bytes_total", "pve_up"} {
		for _, g := range guests {
			out = append(out, map[string]string{"__name__": n, "host": "pve1.example.com", "id": g})
		}
	}
	return out, false, nil
}

func TestListMetrics(t *testing.T) {
	h := &hypervisor{}
	tools := &agent.Tools{Sources: detect.Sources{Metrics: h}, Now: func() time.Time { return now }, Location: time.UTC}
	if !slices.ContainsFunc(tools.Definitions(), func(d llm.Tool) bool { return d.Function.Name == "list_metrics" }) {
		t.Fatal("list_metrics isn't offered with a source that can list metrics")
	}
	got, err := tools.Call(t.Context(), "list_metrics", []byte(`{"contains": "pve", "labels": "{host=\"pve1.example.com\"}"}`))
	if err != nil {
		t.Fatal(err)
	}
	want := `3 metrics have series matching {__name__=~"(?i).*pve.*", host="pve1.example.com"} in the last hour:
pve_cpu_usage_ratio: 5 series; labels: host (1: pve1.example.com), id (5: qemu/101, qemu/102, qemu/104, qemu/105, …)
pve_disk_written_bytes_total: 5 series; labels: host (1: pve1.example.com), id (5: qemu/101, qemu/102, qemu/104, qemu/105, …)
pve_up: 5 series; labels: host (1: pve1.example.com), id (5: qemu/101, qemu/102, qemu/104, qemu/105, …)
`
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if fmt.Sprint(h.asked[1]) != `[{__name__="pve_cpu_usage_ratio", host="pve1.example.com"} {__name__="pve_disk_written_bytes_total", host="pve1.example.com"} {__name__="pve_up", host="pve1.example.com"}]` {
		t.Errorf("described with %q", h.asked[1])
	}

	// A word with regex characters is matched literally; nothing found says what to change; nothing asked is refused.
	if got, _ := tools.Call(t.Context(), "list_metrics", []byte(`{"contains": "nothing.here"}`)); !strings.Contains(got, `__name__=~"(?i).*nothing\\.here.*"`) ||
		!strings.Contains(got, "try another word") {
		t.Errorf("nothing found: %q", got)
	}
	if _, err := tools.Call(t.Context(), "list_metrics", []byte(`{}`)); err == nil {
		t.Error("no word and no labels: no error")
	}
	// An empty metric query points at list_metrics.
	if got, _ := tools.Call(t.Context(), "query_metrics", []byte(`{"query": "nginx_request_duration_seconds_bucket"}`)); !strings.Contains(got, "list_metrics") {
		t.Errorf("empty query: %q", got)
	}
}

// TestListMetricsRelevance checks that a short word's own metric comes first, and that a listed metric without
// series in the hour says so.
func TestListMetricsRelevance(t *testing.T) {
	h := &scrapes{}
	tools := &agent.Tools{Sources: detect.Sources{Metrics: h}, Now: func() time.Time { return now }, Location: time.UTC}
	got, err := tools.Call(t.Context(), "list_metrics", []byte(`{"contains": "UP"}`))
	if err != nil {
		t.Fatal(err)
	}
	want := `3 metrics have series matching {__name__=~"(?i).*UP.*"} in the last hour:
up: 1 series; labels: job (1: node)
upload_bytes_total: no series in the last hour
backup_age_seconds: 1 series; labels: job (1: backup)
`
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// scrapes has a metric named like the word, one starting with it and one containing it; the second has no series.
type scrapes struct{ hypervisor }

func (*scrapes) Names(context.Context, []string, time.Time, time.Time) ([]string, error) {
	return []string{"backup_age_seconds", "up", "upload_bytes_total"}, nil
}

func (*scrapes) SeriesLabels(context.Context, []string, time.Time, time.Time) ([]map[string]string, bool, error) {
	return []map[string]string{{"__name__": "up", "job": "node"}, {"__name__": "backup_age_seconds", "job": "backup"}}, false, nil
}
