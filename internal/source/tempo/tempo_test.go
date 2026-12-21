package tempo_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	pconfig "github.com/prometheus/common/config"

	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/source/tempo"
	"github.com/Scrin/detective/internal/testutil"
)

// TestMetricsQueryRange reads a TraceQL metrics answer as Tempo gives it: labels as OTLP attributes, a sample without
// a value meaning 0, timestamps as strings, and the trace of each exemplar.
func TestMetricsQueryRange(t *testing.T) {
	var series []any
	if err := json.Unmarshal([]byte(`[{
		"labels": [{"key": "resource.service.name", "value": {"stringValue": "checkout"}},
			{"key": "name", "value": {"stringValue": "POST /pay"}},
			{"key": "statusMessage", "value": {"stringValue": "gateway timeout"}},
			{"key": "span.http.response.status_code", "value": {"intValue": "504"}}],
		"samples": [{"timestampMs": "1767225600000", "value": 3}, {"timestampMs": "1767225660000"}],
		"exemplars": [{"labels": [{"key": "trace:id", "value": {"stringValue": "4bf92f3577b34da6"}},
			{"key": "name", "value": {"stringValue": "POST /pay"}}], "value": 3, "timestampMs": "1767225612000"}]
	}]`), &series); err != nil {
		t.Fatal(err)
	}
	f := &testutil.FakeTempo{TraceQLMetric: true, MetricSeries: series}
	srv := httptest.NewServer(f)
	defer srv.Close()
	ep, err := conn.New("tempo", srv.URL, pconfig.DefaultHTTPClientConfig, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	start := time.UnixMilli(1767225600000)
	got, err := tempo.New(ep).MetricsQueryRange(context.Background(), `{ status = error } | count_over_time()`, start, start.Add(time.Minute), time.Minute, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("%d series, want 1", len(got))
	}
	s := got[0]
	if s.Labels["resource.service.name"] != "checkout" || s.Labels["statusMessage"] != "gateway timeout" || s.Labels["span.http.response.status_code"] != "504" {
		t.Errorf("labels %v", s.Labels)
	}
	if len(s.Samples) != 2 || s.Samples[0].V != 3 || s.Samples[1].V != 0 || !s.Samples[1].T.Equal(start.Add(time.Minute)) {
		t.Errorf("samples %+v", s.Samples)
	}
	if len(s.Exemplars) != 1 || s.Exemplars[0].TraceID != "4bf92f3577b34da6" || !s.Exemplars[0].T.Equal(start.Add(12*time.Second)) {
		t.Errorf("exemplars %+v", s.Exemplars)
	}
	if len(f.Queries) != 1 || f.Queries[0] != `{ status = error } | count_over_time()` {
		t.Errorf("queries %q", f.Queries)
	}
}
