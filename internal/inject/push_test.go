package inject_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/inject"
)

// TestPush checks the OTLP JSON the pusher sends: resource attributes, nanosecond timestamps as strings, hex IDs
// and error statuses where OTLP expects them.
func TestPush(t *testing.T) {
	got := map[string]map[string]any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/v1/") {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Content-Type") != "application/json" {
			http.Error(w, "want JSON", http.StatusUnsupportedMediaType)
			return
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		got[r.URL.Path] = body
	}))
	defer srv.Close()
	p := &inject.Pusher{URL: srv.URL}
	ctx := context.Background()
	at := time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)
	lines := inject.Lines(inject.Shop, at.Add(-time.Minute), at)
	if len(lines) != 12+3+6 {
		t.Errorf("%d lines in a minute, want 21", len(lines))
	}
	if err := p.Logs(ctx, lines); err != nil {
		t.Fatal(err)
	}
	if err := p.Metrics(ctx, inject.Shop, at, true); err != nil {
		t.Fatal(err)
	}
	if err := p.Spans(ctx, inject.Shop, at, true); err != nil {
		t.Fatal(err)
	}
	logs, _ := json.Marshal(got["/v1/logs"])
	for _, want := range []string{`"key":"service.name"`, `"key":"k8s.namespace.name"`, `"timeUnixNano":"1793879940000000000"`, `request served`} {
		if !strings.Contains(string(logs), want) {
			t.Errorf("logs lack %s: %s", want, logs[:min(len(logs), 300)])
		}
	}
	metrics, _ := json.Marshal(got["/v1/metrics"])
	if !strings.Contains(string(metrics), `"name":"shop_queue_depth"`) || !strings.Contains(string(metrics), `"asDouble":250`) {
		t.Errorf("metrics = %s", metrics[:min(len(metrics), 300)])
	}
	spans, _ := json.Marshal(got["/v1/traces"])
	if !strings.Contains(string(spans), `"code":2`) || !strings.Contains(string(spans), `"kind":2`) {
		t.Errorf("spans = %s", spans[:min(len(spans), 300)])
	}
	if err := (&inject.Pusher{URL: srv.URL + "/nope"}).Logs(ctx, lines); err == nil {
		t.Error("a refused push isn't an error")
	}
}
