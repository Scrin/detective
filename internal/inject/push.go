package inject

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"time"
)

// Pusher sends synthetic telemetry to an OTLP/HTTP endpoint, such as grafana/otel-lgtm's collector, for demos and
// integration tests. It writes OTLP's JSON encoding directly, so it needs no OpenTelemetry SDK.
type Pusher struct {
	URL    string
	Client *http.Client
}

// Service is a synthetic workload: its resource attributes and what it logs.
type Service struct {
	Cluster, Namespace, Name string
	// Lines are the routine lines it writes, one picked per entry; Every is how often.
	Lines []string
	Every time.Duration
}

// Shop is the demo stack: an API, its database and a checkout service in one namespace.
var Shop = []Service{
	{Cluster: "dev", Namespace: "shop", Name: "api", Every: 5 * time.Second, Lines: []string{
		`level=info msg="request served" path=/items status=200 duration=12ms`,
		`level=info msg="request served" path=/items/42 status=200 duration=8ms`,
		`level=info msg="cache refreshed" entries=1200`,
	}},
	{Cluster: "dev", Namespace: "shop", Name: "db", Every: 20 * time.Second, Lines: []string{
		`level=info msg="checkpoint complete" buffers=812 took=1.2s`,
		`level=info msg="autovacuum finished" table=orders`,
	}},
	{Cluster: "dev", Namespace: "shop", Name: "checkout", Every: 10 * time.Second, Lines: []string{
		`level=info msg="order placed" items=3`,
		`level=warn msg="payment provider slow" took=1.4s`,
	}},
}

// Faults are lines that mean trouble, by service: a full disk, which a signature finds, and an error the services
// never logged before.
var Faults = map[string][]string{
	"db":       {`level=error msg="could not write to file \"pg_wal/xlogtemp.12\": No space left on device"`},
	"checkout": {`level=error msg="upstream connect error: connection refused" upstream=payments:443`},
}

// LogLine is one line for Logs.
type LogLine struct {
	Service *Service
	T       time.Time
	Line    string
}

// Lines writes the routine lines of services from start up to end.
func Lines(services []Service, start, end time.Time) []LogLine {
	var out []LogLine
	for i := range services {
		s := &services[i]
		n := 0
		for t := start; t.Before(end); t = t.Add(s.Every) {
			out = append(out, LogLine{Service: s, T: t, Line: s.Lines[n%len(s.Lines)]})
			n++
		}
	}
	return out
}

// Logs sends lines, batched by service.
func (p *Pusher) Logs(ctx context.Context, lines []LogLine) error {
	type record struct {
		TimeUnixNano string         `json:"timeUnixNano"`
		SeverityText string         `json:"severityText,omitempty"`
		Body         map[string]any `json:"body"`
	}
	by := map[*Service][]record{}
	for _, l := range lines {
		by[l.Service] = append(by[l.Service], record{TimeUnixNano: nanos(l.T), Body: map[string]any{"stringValue": l.Line}})
	}
	var resources []any
	for s, rs := range by {
		resources = append(resources, map[string]any{
			"resource":  map[string]any{"attributes": s.attributes()},
			"scopeLogs": []any{map[string]any{"scope": map[string]any{"name": "detective-inject"}, "logRecords": rs}},
		})
	}
	return p.post(ctx, "/v1/logs", map[string]any{"resourceLogs": resources})
}

// Metrics sends each service's gauges at t: a request rate with a daily cycle and a queue depth.
func (p *Pusher) Metrics(ctx context.Context, services []Service, t time.Time, fault bool) error {
	var resources []any
	for i := range services {
		s := &services[i]
		hour := float64(t.Hour()) + float64(t.Minute())/60
		rate := 20 + 10*math.Sin((hour-9)/24*2*math.Pi)
		queue := 3.0
		if fault && Faults[s.Name] != nil {
			queue = 250
		}
		point := func(v float64) map[string]any {
			return map[string]any{"timeUnixNano": nanos(t), "asDouble": v}
		}
		resources = append(resources, map[string]any{
			"resource": map[string]any{"attributes": s.attributes()},
			"scopeMetrics": []any{map[string]any{"scope": map[string]any{"name": "detective-inject"}, "metrics": []any{
				map[string]any{"name": "shop_requests_per_second", "gauge": map[string]any{"dataPoints": []any{point(rate)}}},
				map[string]any{"name": "shop_queue_depth", "gauge": map[string]any{"dataPoints": []any{point(queue)}}},
			}}},
		})
	}
	return p.post(ctx, "/v1/metrics", map[string]any{"resourceMetrics": resources})
}

// Spans sends one request trace per service at t: a server span, failed when fault is set and the service has
// faults.
func (p *Pusher) Spans(ctx context.Context, services []Service, t time.Time, fault bool) error {
	var resources []any
	for i := range services {
		s := &services[i]
		status := map[string]any{"code": 1}
		if fault && Faults[s.Name] != nil {
			status = map[string]any{"code": 2, "message": Faults[s.Name][0]}
		}
		resources = append(resources, map[string]any{
			"resource": map[string]any{"attributes": s.attributes()},
			"scopeSpans": []any{map[string]any{"scope": map[string]any{"name": "detective-inject"}, "spans": []any{map[string]any{
				"traceId": randomHex(16), "spanId": randomHex(8), "name": "GET /" + s.Name, "kind": 2,
				"startTimeUnixNano": nanos(t.Add(-40 * time.Millisecond)), "endTimeUnixNano": nanos(t), "status": status,
			}}}},
		})
	}
	return p.post(ctx, "/v1/traces", map[string]any{"resourceSpans": resources})
}

func (s *Service) attributes() []any {
	attr := func(k, v string) any { return map[string]any{"key": k, "value": map[string]any{"stringValue": v}} }
	return []any{
		attr("service.name", s.Name), attr("service.namespace", s.Namespace),
		attr("k8s.cluster.name", s.Cluster), attr("k8s.namespace.name", s.Namespace),
	}
}

func (p *Pusher) post(ctx context.Context, path string, body any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.URL+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	client := p.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("%s: %s: %s", path, resp.Status, bytes.TrimSpace(msg))
	}
	return nil
}

func nanos(t time.Time) string { return strconv.FormatInt(t.UnixNano(), 10) }

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
