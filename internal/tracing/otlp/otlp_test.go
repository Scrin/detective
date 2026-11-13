package otlp_test

import (
	"compress/gzip"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	pconfig "github.com/prometheus/common/config"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/tracing"
	"github.com/Scrin/detective/internal/tracing/otlp"
)

// collector is an OTLP/HTTP endpoint that keeps what it's sent, failing the first fail requests with 503.
type collector struct {
	mu       sync.Mutex
	fail     int
	requests []*http.Request
	spans    []*tracepb.Span
	resource map[string]string
}

func (c *collector) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests = append(c.requests, r)
	if c.fail > 0 {
		c.fail--
		w.Header().Set("Retry-After", "0")
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return
	}
	body := io.Reader(r.Body)
	if r.Header.Get("Content-Encoding") == "gzip" {
		zr, err := gzip.NewReader(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		body = zr
	}
	b, _ := io.ReadAll(body)
	var td tracepb.TracesData
	if err := proto.Unmarshal(b, &td); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	for _, rs := range td.ResourceSpans {
		c.resource = map[string]string{}
		for _, kv := range rs.GetResource().GetAttributes() {
			c.resource[kv.Key] = kv.GetValue().GetStringValue()
		}
		for _, ss := range rs.ScopeSpans {
			c.spans = append(c.spans, ss.Spans...)
		}
	}
	w.Header().Set("Content-Type", "application/x-protobuf")
}

func (c *collector) span(name string) *tracepb.Span {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range c.spans {
		if s.Name == name {
			return s
		}
	}
	return nil
}

func strAttr(s *tracepb.Span, key string) string {
	for _, kv := range s.Attributes {
		if kv.Key == key {
			return kv.GetValue().GetStringValue()
		}
	}
	return ""
}

// TestExport sets tracing up against a collector behind Basic auth that's busy at first, and checks what arrives:
// the spans, their tree, the resource and the request.
func TestExport(t *testing.T) {
	c := &collector{fail: 1}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != "detective" || p != "secret" {
			http.Error(w, "unauthorised", http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/v1/traces" {
			http.NotFound(w, r)
			return
		}
		c.ServeHTTP(w, r)
	}))
	defer srv.Close()
	pw := filepath.Join(t.TempDir(), "password")
	if err := os.WriteFile(pw, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse([]byte(`
tracing:
  endpoint: `+srv.URL+`
  http_config: { basic_auth: { username: detective, password_file: `+pw+` } }
  resource_attributes: { host.name: host1.example.com }
`), ".")
	if err != nil {
		t.Fatal(err)
	}
	s, err := otlp.Resolve(cfg, func(string) string { return "" })
	if err != nil || s.URL != srv.URL+"/v1/traces" {
		t.Fatalf("settings = %+v, %v", s, err)
	}
	reg := prometheus.NewRegistry()
	tp, err := otlp.Setup(t.Context(), s, otlp.Options{Registerer: reg, Command: "run"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = otlp.Setup(context.Background(), nil, otlp.Options{}) })

	ctx, root := tracing.Start(t.Context(), "evaluate")
	_, child := tracing.Start(ctx, "query prometheus", trace.WithSpanKind(trace.SpanKindClient), trace.WithAttributes(tracing.Query.String("up")))
	tracing.Fail(child, io.ErrUnexpectedEOF)
	child.End()
	root.End()
	if err := tp.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}

	r, q := c.span("evaluate"), c.span("query prometheus")
	if r == nil || q == nil {
		t.Fatalf("spans received: %v", c.spans)
	}
	if string(q.ParentSpanId) != string(r.SpanId) || string(q.TraceId) != string(r.TraceId) {
		t.Error("the query isn't the evaluation's child")
	}
	if q.Kind != tracepb.Span_SPAN_KIND_CLIENT || q.Status.Code != tracepb.Status_STATUS_CODE_ERROR || strAttr(q, "detective.query") != "up" {
		t.Errorf("query span = kind %v, status %v, attributes %v", q.Kind, q.Status, q.Attributes)
	}
	if c.resource["service.name"] != "detective" || c.resource["host.name"] != "host1.example.com" || c.resource["service.instance.id"] == "" {
		t.Errorf("resource = %v", c.resource)
	}
	if len(c.requests) != 2 {
		t.Errorf("%d requests, want a 503 and its retry", len(c.requests))
	}
	last := c.requests[len(c.requests)-1]
	if last.Header.Get("Content-Type") != "application/x-protobuf" || last.Header.Get("Content-Encoding") != "gzip" || last.Header.Get("Traceparent") != "" {
		t.Errorf("export headers = %v", last.Header)
	}
	if got := sum(t, reg, "detective_spans_exported_total"); got != 2 {
		t.Errorf("detective_spans_exported_total = %v, want 2", got)
	}
	if got := sum(t, reg, "detective_spans_total"); got != 2 {
		t.Errorf("detective_spans_total = %v, want 2", got)
	}
}

// sum adds up the counters named name.
func sum(t *testing.T, reg *prometheus.Registry, name string) float64 {
	t.Helper()
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	total := 0.0
	for _, mf := range mfs {
		if mf.GetName() == name {
			for _, m := range mf.GetMetric() {
				total += m.GetCounter().GetValue()
			}
		}
	}
	return total
}

// TestSampling keeps every trace but evaluations at evaluation_sampling 0, and follows a caller's decision.
func TestSampling(t *testing.T) {
	c := &collector{}
	srv := httptest.NewServer(c)
	defer srv.Close()
	s := &otlp.Settings{
		URL: srv.URL + "/v1/traces", HTTPConfig: pconfig.DefaultHTTPClientConfig, Timeout: 5 * time.Second,
		Sampling: 1, EvaluationSampling: 0, Propagate: true,
	}
	tp, err := otlp.Setup(t.Context(), s, otlp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = otlp.Setup(context.Background(), nil, otlp.Options{}) })
	_, ev := tracing.Start(t.Context(), tracing.EvaluationSpan)
	ev.End()
	_, tr := tracing.Start(t.Context(), "invoke_agent triage")
	tr.End()
	// A caller that didn't sample, such as a proxy sampling a share of requests.
	unsampled := tracing.Extract(t.Context(), propagation.HeaderCarrier{"Traceparent": {"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-00"}})
	_, req := tracing.Start(unsampled, "GET /api/status")
	req.End()
	if err := tp.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if c.span(tracing.EvaluationSpan) != nil || c.span("GET /api/status") != nil || c.span("invoke_agent triage") == nil {
		t.Errorf("exported %v; want only the triage", c.spans)
	}
}

func TestPartialSuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// ExportTraceServiceResponse{partial_success: {rejected_spans: 1, error_message: "too old"}}
		_, _ = w.Write([]byte{0x0a, 0x0b, 0x08, 0x01, 0x12, 0x07, 't', 'o', 'o', ' ', 'o', 'l', 'd'})
	}))
	defer srv.Close()
	var logged strings.Builder
	log := slog.New(slog.NewTextHandler(&logged, nil))
	s := &otlp.Settings{URL: srv.URL, HTTPConfig: pconfig.DefaultHTTPClientConfig, Timeout: 5 * time.Second, Sampling: 1, EvaluationSampling: 1}
	tp, err := otlp.Setup(t.Context(), s, otlp.Options{Log: log})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = otlp.Setup(context.Background(), nil, otlp.Options{}) })
	_, sp := tracing.Start(t.Context(), "x")
	sp.End()
	_ = tp.Shutdown(t.Context())
	if !strings.Contains(logged.String(), "rejected 1 spans: too old") || !strings.Contains(logged.String(), "level=WARN") {
		t.Errorf("log = %s", logged.String())
	}
}

func TestResolveEnv(t *testing.T) {
	env := func(kv map[string]string) func(string) string { return func(k string) string { return kv[k] } }
	none := &config.Config{}
	if s, err := otlp.Resolve(none, env(nil)); s != nil || err != nil {
		t.Errorf("no section and no variables: %+v, %v; want off", s, err)
	}
	s, err := otlp.Resolve(none, env(map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT":    "https://otlp.example.com/",
		"OTEL_EXPORTER_OTLP_HEADERS":     "Authorization=Basic%20ZGV0ZWN0aXZlOnNlY3JldA==,X-Scope-OrgID=tenant1",
		"OTEL_RESOURCE_ATTRIBUTES":       "host.name=host1.example.com,deployment.environment.name=staging",
		"OTEL_SERVICE_NAME":              "detective-staging",
		"OTEL_TRACES_SAMPLER":            "parentbased_traceidratio",
		"OTEL_TRACES_SAMPLER_ARG":        "0.25",
		"OTEL_EXPORTER_OTLP_TIMEOUT":     "2500",
		"OTEL_EXPORTER_OTLP_PROTOCOL":    "http/protobuf",
		"OTEL_EXPORTER_OTLP_CERTIFICATE": "/etc/ssl/ca.pem",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if s.URL != "https://otlp.example.com/v1/traces" || s.Headers["Authorization"] != "Basic ZGV0ZWN0aXZlOnNlY3JldA==" || s.Headers["X-Scope-OrgID"] != "tenant1" ||
		s.Resource["service.name"] != "detective-staging" || s.Resource["deployment.environment.name"] != "staging" || s.Sampling != 0.25 ||
		s.EvaluationSampling != 0.25 || s.Timeout != 2500*time.Millisecond || s.HTTPConfig.TLSConfig.CAFile != "/etc/ssl/ca.pem" || !s.FromEnv ||
		!s.Propagate || s.CaptureLLMContent {
		t.Errorf("settings = %+v", s)
	}
	if s, _ := otlp.Resolve(none, env(map[string]string{
		"OTEL_EXPORTER_OTLP_ENDPOINT": "https://otlp.example.com", "OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT": "true",
	})); s == nil || !s.CaptureLLMContent {
		t.Errorf("message content wasn't turned on: %+v", s)
	}
	if s, _ := otlp.Resolve(none, env(map[string]string{"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": "https://otlp.example.com/custom/path"})); s.URL != "https://otlp.example.com/custom/path" {
		t.Errorf("a traces endpoint is used as it is, got %s", s.URL)
	}
	for _, off := range []map[string]string{
		{"OTEL_EXPORTER_OTLP_ENDPOINT": "https://otlp.example.com", "OTEL_SDK_DISABLED": "true"},
		{"OTEL_EXPORTER_OTLP_ENDPOINT": "https://otlp.example.com", "OTEL_TRACES_EXPORTER": "none"},
	} {
		if s, err := otlp.Resolve(none, env(off)); s != nil || err != nil {
			t.Errorf("%v: %+v, %v; want off", off, s, err)
		}
	}
	for _, tc := range []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "https://otlp.example.com", "OTEL_EXPORTER_OTLP_PROTOCOL": "grpc"}, "sends only http/protobuf"},
		{map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "otlp:4318"}, "isn't an http or https URL"},
		{map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "https://otlp.example.com", "OTEL_TRACES_SAMPLER": "jaeger_remote"}, "OTEL_TRACES_SAMPLER=jaeger_remote"},
		{map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "https://otlp.example.com", "OTEL_TRACES_EXPORTER": "zipkin"}, "exports only otlp"},
		{map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "https://otlp.example.com", "OTEL_EXPORTER_OTLP_HEADERS": "novalue"}, "key=value"},
	} {
		if _, err := otlp.Resolve(none, env(tc.env)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: %v, want %q", tc.env, err, tc.want)
		}
	}
	// The section wins over the variables.
	cfg, err := config.Parse([]byte("tracing: { endpoint: 'https://traces.example.com/v1/traces' }\n"), ".")
	if err != nil {
		t.Fatal(err)
	}
	if s, _ := otlp.Resolve(cfg, env(map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "https://otlp.example.com"})); s.URL != "https://traces.example.com/v1/traces" || s.FromEnv {
		t.Errorf("settings = %+v, want the section's", s)
	}
}
