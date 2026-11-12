package runner

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/tracing"
	"github.com/Scrin/detective/internal/tracing/tracingtest"
)

// TestExemplars serves a traced query's and LLM request's durations with their trace as an exemplar, in the
// OpenMetrics format a scraper asks for, and an untraced one without.
func TestExemplars(t *testing.T) {
	tracingtest.Record(t)
	reg := prometheus.NewRegistry()
	m := newMetrics(reg)
	ctx, span := tracing.Start(t.Context(), "query prometheus")
	m.observeQuery(ctx, query.Request{Backend: "prometheus", Took: 2 * time.Second})
	m.observeLLM(ctx, "triage", 30*time.Second, nil)
	m.observeQuery(context.Background(), query.Request{Backend: "loki", Took: time.Second})
	span.End()

	srv := httptest.NewServer(promhttp.HandlerFor(reg, promhttp.HandlerOpts{EnableOpenMetrics: true}))
	defer srv.Close()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL, nil)
	req.Header.Set("Accept", "application/openmetrics-text;version=1.0.0")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	id := span.SpanContext().TraceID().String()
	for _, want := range []string{
		`detective_query_duration_seconds_bucket{backend="prometheus",le="2.5"} 1 # {trace_id="` + id + `"} 2`,
		`detective_llm_request_duration_seconds_bucket{purpose="triage",result="ok",le="30.0"} 1 # {trace_id="` + id + `"} 30`,
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("no %s in\n%s", want, grep(string(body), "_bucket"))
		}
	}
	if strings.Contains(grep(string(body), `backend="loki"`), "trace_id") {
		t.Error("an untraced query has an exemplar")
	}
}

func grep(s, sub string) string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, sub) {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}
