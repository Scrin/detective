package tempo_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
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

// TestTrace reads a trace as Tempo gives it: each span with its HTTP status, by either convention, and what its first
// error event says, as OpenTelemetry's and OpenTracing's libraries write one; other events say nothing.
func TestTrace(t *testing.T) {
	trace := `{"resourceSpans": [{
		"resource": {"attributes": [{"key": "service.name", "value": {"stringValue": "checkout"}}]},
		"scopeSpans": [{"spans": [
			{"name": "GET /cart", "startTimeUnixNano": "1767225600000000000", "endTimeUnixNano": "1767225601000000000", "status": {"code": "STATUS_CODE_ERROR"},
				"attributes": [{"key": "http.status_code", "value": {"intValue": "404"}}, {"key": "sampled", "value": {"boolValue": true}},
					{"key": "tags", "value": {"arrayValue": {"values": [{"stringValue": "a"}]}}}],
				"events": [{"timeUnixNano": "1767225600500000000", "name": "sent", "attributes": [{"key": "message", "value": {"stringValue": "bye"}}]},
					{"name": "error", "attributes": [{"key": "error.kind", "value": {"stringValue": "<class 'shop.NotFoundError'>"}},
						{"key": "message", "value": {"stringValue": "404: No such cart"}}]}]},
			{"name": "charge", "startTimeUnixNano": "1767225600000000000", "endTimeUnixNano": "1767225602000000000",
				"status": {"code": "STATUS_CODE_ERROR", "message": "failed"},
				"attributes": [{"key": "http.response.status_code", "value": {"intValue": "502"}}],
				"events": [{"name": "exception", "attributes": [{"key": "exception.type", "value": {"stringValue": "TimeoutError"}}]},
					{"name": "exception", "attributes": [{"key": "exception.message", "value": {"stringValue": "a later one"}}]}]},
			{"name": "db", "startTimeUnixNano": "1767225600000000000", "endTimeUnixNano": "1767225600200000000", "status": {}}]}]}]}`
	srv := httptest.NewServer(&testutil.FakeTempo{Traces: map[string]json.RawMessage{"4bf92f": json.RawMessage(trace)}})
	defer srv.Close()
	ep, err := conn.New("tempo", srv.URL, pconfig.DefaultHTTPClientConfig, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	got, err := tempo.New(ep).Trace(t.Context(), "4bf92f")
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Unix(1767225600, 0)
	want := []tempo.Span{
		{Service: "checkout", Name: "GET /cart", Start: t0, End: t0.Add(time.Second), Error: true, HTTPStatus: "404", ErrorEvent: "shop.NotFoundError: 404: No such cart"},
		{Service: "checkout", Name: "charge", Start: t0, End: t0.Add(2 * time.Second), Error: true, StatusMessage: "failed", HTTPStatus: "502", ErrorEvent: "TimeoutError"},
		{Service: "checkout", Name: "db", Start: t0, End: t0.Add(200 * time.Millisecond)},
	}
	if !slices.Equal(got, want) {
		t.Errorf("got\n%+v\nwant\n%+v", got, want)
	}
}

// TestErrorReason: an error's type and message, either alone when there's no other, and the type once.
func TestErrorReason(t *testing.T) {
	for _, tc := range []struct{ kind, message, want string }{
		{"*fs.PathError", "open cart.db: no such file", "*fs.PathError: open cart.db: no such file"},
		{"ValueError", "ValueError: bad amount", "ValueError: bad amount"},
		{"", "connection refused", "connection refused"},
		{"<class 'asyncio.CancelledError'>", " ", "asyncio.CancelledError"},
		{"", "", ""},
	} {
		if got := tempo.ErrorReason(map[string]string{tempo.ExceptionTypeAttr: tc.kind, tempo.ExceptionMessageAttr: tc.message}); got != tc.want {
			t.Errorf("%q, %q: got %q, want %q", tc.kind, tc.message, got, tc.want)
		}
	}
}
