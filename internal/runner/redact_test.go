package runner

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	v1 "github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/redact"
	"github.com/Scrin/detective/internal/source/loki"
)

// labelValues answers the metrics store's and Loki's requests for a label's values, and records them.
type labelValues struct {
	values map[string][]string
	asked  []string
}

func (a *labelValues) QueryRange(context.Context, string, v1.Range, ...v1.Option) (model.Value, v1.Warnings, v1.Infos, error) {
	return nil, nil, nil, errors.New("no range queries here")
}

func (a *labelValues) Series(context.Context, []string, time.Time, time.Time, ...v1.Option) ([]model.LabelSet, v1.Warnings, v1.Infos, error) {
	return nil, nil, nil, nil
}

func (a *labelValues) LabelValues(_ context.Context, label string, matches []string, _, _ time.Time, _ ...v1.Option) (model.LabelValues, v1.Warnings, v1.Infos, error) {
	a.asked = append(a.asked, "prometheus "+label+" "+strings.Join(matches, " "))
	var out model.LabelValues
	for _, v := range a.values[label] {
		out = append(out, model.LabelValue(v))
	}
	return out, nil, nil, nil
}

type lokiLabelValues struct{ *labelValues }

func (l lokiLabelValues) MetricRange(context.Context, string, time.Time, time.Time, time.Duration) ([]loki.MatrixSeries, error) {
	return nil, nil
}

func (l lokiLabelValues) Logs(context.Context, string, time.Time, time.Time, int) ([]loki.Stream, error) {
	return nil, nil
}

func (l lokiLabelValues) LabelValues(_ context.Context, name, query string, _, _ time.Time) ([]string, error) {
	l.asked = append(l.asked, "loki "+name+" "+query)
	return l.values["loki:"+name], nil
}

// TestLearnMasked: the masked labels' values are read from the metrics store and Loki, in the jobs they're masked in,
// once an hour, and from the learned models' series as they come; the redactor then masks them wherever they're
// written, and the gauge counts them.
func TestLearnMasked(t *testing.T) {
	cfg := config.Config{Redact: config.Redact{MaskLabels: []config.MaskLabel{{Label: "friendly_name", Jobs: []string{"homeassistant", "zigbee2mqtt"}}}}}
	red, err := redact.ForConfig(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	api := &labelValues{values: map[string][]string{"friendly_name": {"Living Room Lamp", "TV"}, "loki:friendly_name": {"Hall light"}}}
	t0 := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	clk := clock.NewManual(t0)
	r := &Runner{
		cfg: &cfg, clk: clk, log: slog.New(slog.DiscardHandler), logs: newLoggers(nil), m: newMetrics(prometheus.NewRegistry()), red: red,
		metricsQ: query.NewMetrics(api, 1), logsQ: query.NewLogs(lokiLabelValues{api}),
	}
	r.learnMasked(t.Context())
	selector := `{job=~"homeassistant|zigbee2mqtt"}`
	if want := []string{"prometheus friendly_name " + selector, "loki friendly_name " + selector}; !slices.Equal(api.asked, want) {
		t.Errorf("asked %q, want %q", api.asked, want)
	}
	r.learnSeries(map[string]string{"job": "homeassistant", "friendly_name": "Sauna heater"})
	r.learnSeries(map[string]string{"job": "node", "friendly_name": "Server room"})
	got := red.String("Living Room Lamp, Hall light and Sauna heater are on; TV off; Server room warm")
	for _, v := range []string{"Living Room Lamp", "Hall light", "Sauna heater"} {
		if strings.Contains(got, v) {
			t.Errorf("%q left in %q", v, got)
		}
	}
	if !strings.Contains(got, "TV off") || !strings.Contains(got, "Server room") {
		t.Errorf("%q: want the short value and another job's left", got)
	}
	r.learnMasked(t.Context())
	if v := read(r.m.knownValues.WithLabelValues("friendly_name")); v != 3 || len(api.asked) != 2 {
		t.Errorf("known %v, asked %d times; want 3 known, and no reading again within the hour", v, len(api.asked))
	}
	clk.Set(t0.Add(time.Hour))
	if r.learnMasked(t.Context()); len(api.asked) != 4 {
		t.Errorf("asked %d times after an hour, want 4", len(api.asked))
	}
}
