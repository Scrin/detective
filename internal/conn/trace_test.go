package conn_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	pconfig "github.com/prometheus/common/config"
	"go.opentelemetry.io/otel/trace"

	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/tracing"
	"github.com/Scrin/detective/internal/tracing/tracingtest"
)

// TestTracedRequest sends a request inside a span: it goes out as a CLIENT span under it, carrying the trace context
// so the backend's spans join the trace, and the span lasts until the body is read.
func TestTracedRequest(t *testing.T) {
	rec := tracingtest.Record(t)
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = w.Write([]byte(`{"status":"success"}`))
	}))
	defer srv.Close()
	ep, err := conn.New("prometheus", srv.URL+"/prometheus", pconfig.DefaultHTTPClientConfig, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	ctx, parent := tracing.Start(t.Context(), "detect up")
	resp, err := ep.Do(ctx, http.MethodGet, "/api/v1/query_range", map[string][]string{"query": {"up"}}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(tracingtest.Named(rec, "GET prometheus")) != 0 {
		t.Error("the request's span ended before its body was read")
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	parent.End()

	spans := tracingtest.Named(rec, "GET prometheus")
	if len(spans) != 1 {
		t.Fatalf("spans: %v", rec.Ended())
	}
	s := spans[0]
	if s.SpanKind() != trace.SpanKindClient || s.Parent().SpanID() != parent.SpanContext().SpanID() {
		t.Errorf("kind %v, parent %v; want a CLIENT child of the detect span", s.SpanKind(), s.Parent())
	}
	if tracingtest.Attr(s, "http.response.status_code") != "200" || tracingtest.Attr(s, "url.full") != srv.URL+"/prometheus/api/v1/query_range" ||
		tracingtest.Attr(s, "server.address") != "127.0.0.1" {
		t.Errorf("attributes = %v", s.Attributes())
	}
	want := "00-" + s.SpanContext().TraceID().String() + "-" + s.SpanContext().SpanID().String() + "-01"
	if got.Get("Traceparent") != want {
		t.Errorf("traceparent = %q, want %q", got.Get("Traceparent"), want)
	}

	// Without propagation, the request is still a span, but the backend isn't told.
	tracing.Configure(true, false, true)
	resp, err = ep.Do(ctx, http.MethodGet, "/", nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if got.Get("Traceparent") != "" {
		t.Errorf("traceparent sent with propagation off: %q", got.Get("Traceparent"))
	}

	// Nor is it told about a bulk read, whose backend spans would make the trace too big to keep.
	tracing.Configure(true, true, true)
	resp, err = ep.Do(tracing.Bulk(ctx), http.MethodGet, "/", nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if got.Get("Traceparent") != "" || len(tracingtest.Named(rec, "GET prometheus")) != 3 {
		t.Errorf("a bulk read: traceparent %q, %d spans; want none sent, and its span kept", got.Get("Traceparent"), len(tracingtest.Named(rec, "GET prometheus")))
	}

	// The tracing endpoint's own requests aren't traced.
	untraced, err := conn.New("tracing", srv.URL, pconfig.DefaultHTTPClientConfig, 5*time.Second, conn.WithoutTracing())
	if err != nil {
		t.Fatal(err)
	}
	resp, err = untraced.Do(ctx, http.MethodPost, "/v1/traces", nil, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if got.Get("Traceparent") != "" || len(tracingtest.Named(rec, "POST tracing")) != 0 {
		t.Error("the tracing endpoint's request was traced")
	}
}
