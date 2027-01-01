// Package tempo is a thin client for the Tempo HTTP API. Tempo's own Go module is AGPL and heavy, so it isn't used.
package tempo

import (
	"cmp"
	"context"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Scrin/detective/internal/conn"
)

// Client reads from Tempo.
type Client struct {
	ep *conn.Endpoint
}

// New returns a client for the Tempo API at ep.
func New(ep *conn.Endpoint) *Client { return &Client{ep: ep} }

// BuildInfo is Tempo's version information.
type BuildInfo struct {
	Version  string `json:"version"`
	Revision string `json:"revision"`
}

// BuildInfo returns Tempo's version.
func (c *Client) BuildInfo(ctx context.Context) (BuildInfo, error) {
	var bi BuildInfo
	err := c.ep.GetJSON(ctx, "/api/status/buildinfo", nil, &bi)
	return bi, err
}

// TagScope is a set of attribute names in one scope, such as resource or span.
type TagScope struct {
	Name string   `json:"name"`
	Tags []string `json:"tags"`
}

// Tags returns attribute names in scope (resource, span, intrinsic, or empty for all) seen between start and end.
func (c *Client) Tags(ctx context.Context, scope string, start, end time.Time) ([]TagScope, error) {
	q := timeRange(start, end)
	if scope != "" {
		q.Set("scope", scope)
	}
	var r struct {
		Scopes []TagScope `json:"scopes"`
	}
	err := c.ep.GetJSON(ctx, "/api/v2/search/tags", q, &r)
	return r.Scopes, err
}

// TagValues returns the values of a scoped attribute, such as resource.service.name, seen between start and end.
func (c *Client) TagValues(ctx context.Context, tag string, start, end time.Time) ([]string, error) {
	var r struct {
		TagValues []struct {
			Type  string `json:"type"`
			Value string `json:"value"`
		} `json:"tagValues"`
	}
	if err := c.ep.GetJSON(ctx, "/api/v2/search/tag/"+url.PathEscape(tag)+"/values", timeRange(start, end), &r); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(r.TagValues))
	for _, v := range r.TagValues {
		out = append(out, v.Value)
	}
	return out, nil
}

// MetricSeries is one series of a TraceQL metrics query: its labels, by attribute name as the query grouped by them
// (resource.service.name, name, statusMessage), its samples, a step apart, and a few exemplars.
type MetricSeries struct {
	Labels    map[string]string
	Samples   []Sample
	Exemplars []Exemplar
}

// Sample is a series' value at a step.
type Sample struct {
	T time.Time
	V float64
}

// Exemplar is a span behind a series, with the trace it's in.
type Exemplar struct {
	T       time.Time
	TraceID string
}

// MetricsQueryRange runs a TraceQL metrics query from start to end at step, asking for up to exemplars exemplars (0:
// Tempo's default). It needs TraceQL metrics enabled in Tempo.
func (c *Client) MetricsQueryRange(ctx context.Context, query string, start, end time.Time, step time.Duration, exemplars int) ([]MetricSeries, error) {
	q := timeRange(start, end)
	q.Set("q", query)
	q.Set("step", step.String())
	if exemplars > 0 {
		q.Set("exemplars", strconv.Itoa(exemplars))
	}
	var r struct {
		Series []struct {
			Labels  []attribute `json:"labels"`
			Samples []struct {
				TimestampMs string  `json:"timestampMs"`
				Value       float64 `json:"value"`
			} `json:"samples"`
			Exemplars []struct {
				Labels      []attribute `json:"labels"`
				TimestampMs string      `json:"timestampMs"`
			} `json:"exemplars"`
		} `json:"series"`
	}
	if err := c.ep.GetJSON(ctx, "/api/metrics/query_range", q, &r); err != nil {
		return nil, err
	}
	out := make([]MetricSeries, 0, len(r.Series))
	for _, s := range r.Series {
		ms := MetricSeries{Labels: make(map[string]string, len(s.Labels))}
		for _, l := range s.Labels {
			ms.Labels[l.Key] = l.Value.String()
		}
		for _, p := range s.Samples {
			ms.Samples = append(ms.Samples, Sample{T: unixMilli(p.TimestampMs), V: p.Value})
		}
		for _, e := range s.Exemplars {
			for _, l := range e.Labels {
				if l.Key == "trace:id" {
					ms.Exemplars = append(ms.Exemplars, Exemplar{T: unixMilli(e.TimestampMs), TraceID: l.Value.String()})
				}
			}
		}
		out = append(out, ms)
	}
	return out, nil
}

// TraceHit is a trace that a search matched.
type TraceHit struct {
	TraceID         string `json:"traceID"`
	RootServiceName string `json:"rootServiceName"`
	RootTraceName   string `json:"rootTraceName"`
	StartUnixNano   string `json:"startTimeUnixNano"`
	DurationMs      int    `json:"durationMs"`
}

// Search returns up to limit traces matching a TraceQL query between start and end.
func (c *Client) Search(ctx context.Context, query string, start, end time.Time, limit int) ([]TraceHit, error) {
	q := timeRange(start, end)
	q.Set("q", query)
	q.Set("limit", strconv.Itoa(limit))
	var r struct {
		Traces []TraceHit `json:"traces"`
	}
	err := c.ep.GetJSON(ctx, "/api/search", q, &r)
	return r.Traces, err
}

// Span is one span of a trace, reduced to what a summary needs.
type Span struct {
	Service    string
	Name       string
	Start, End time.Time
	Error      bool
	// StatusMessage is the span's status message, when it has one.
	StatusMessage string
	// HTTPStatus is the HTTP status the request was answered with, when the span says.
	HTTPStatus string
	// ErrorEvent is what the span's first error event says went wrong, as ErrorReason puts it.
	ErrorEvent string
}

// The attributes an HTTP request's status is in, by OpenTelemetry's current conventions and the ones before.
const (
	HTTPStatusAttr    = "http.response.status_code"
	OldHTTPStatusAttr = "http.status_code"
)

// What failed is often only in an event on the span: OpenTelemetry's SDKs record an exception as an event
// ExceptionEvent, with its type and message, and OpenTracing's, which services still send through Jaeger's libraries,
// as an event ErrorEvent with the two in other attributes.
const (
	ExceptionEvent       = "exception"
	ExceptionTypeAttr    = "exception.type"
	ExceptionMessageAttr = "exception.message"
	ErrorEvent           = "error"
	ErrorKindAttr        = "error.kind"
	ErrorMessageAttr     = "message"
)

// pythonClassRE matches how Python prints a class, as its OpenTracing library gives an error's kind.
var pythonClassRE = regexp.MustCompile(`^<class '(.+)'>$`)

// ErrorReason is what an error event's attributes, by name, say went wrong: the error's type and message, or the one
// there is. A type the message holds already isn't repeated. It's "" when the event has neither.
func ErrorReason(attrs map[string]string) string {
	kind := strings.TrimSpace(cmp.Or(attrs[ExceptionTypeAttr], attrs[ErrorKindAttr]))
	if m := pythonClassRE.FindStringSubmatch(kind); m != nil {
		kind = m[1]
	}
	msg := strings.TrimSpace(cmp.Or(attrs[ExceptionMessageAttr], attrs[ErrorMessageAttr]))
	if kind == "" || msg == "" || strings.Contains(msg, kind) {
		return cmp.Or(msg, kind)
	}
	return kind + ": " + msg
}

// Trace returns a trace's spans.
func (c *Client) Trace(ctx context.Context, id string) ([]Span, error) {
	var r struct {
		Trace struct {
			ResourceSpans []struct {
				Resource struct {
					Attributes []attribute `json:"attributes"`
				} `json:"resource"`
				ScopeSpans []struct {
					Spans []struct {
						Name              string `json:"name"`
						StartTimeUnixNano string `json:"startTimeUnixNano"`
						EndTimeUnixNano   string `json:"endTimeUnixNano"`
						Status            struct {
							Code    string `json:"code"`
							Message string `json:"message"`
						} `json:"status"`
						Attributes []attribute `json:"attributes"`
						Events     []struct {
							Name       string      `json:"name"`
							Attributes []attribute `json:"attributes"`
						} `json:"events"`
					} `json:"spans"`
				} `json:"scopeSpans"`
			} `json:"resourceSpans"`
		} `json:"trace"`
	}
	if err := c.ep.GetJSON(ctx, "/api/v2/traces/"+url.PathEscape(id), nil, &r); err != nil {
		return nil, err
	}
	var out []Span
	for _, rs := range r.Trace.ResourceSpans {
		service := ""
		for _, a := range rs.Resource.Attributes {
			if a.Key == "service.name" {
				service = a.Value.StringValue
			}
		}
		for _, ss := range rs.ScopeSpans {
			for _, sp := range ss.Spans {
				span := Span{
					Service: service, Name: sp.Name, Start: unixNano(sp.StartTimeUnixNano), End: unixNano(sp.EndTimeUnixNano),
					Error: sp.Status.Code == "STATUS_CODE_ERROR", StatusMessage: sp.Status.Message,
				}
				attrs := values(sp.Attributes)
				span.HTTPStatus = cmp.Or(attrs[HTTPStatusAttr], attrs[OldHTTPStatusAttr])
				for _, e := range sp.Events {
					if span.ErrorEvent == "" && (e.Name == ExceptionEvent || e.Name == ErrorEvent) {
						span.ErrorEvent = ErrorReason(values(e.Attributes))
					}
				}
				out = append(out, span)
			}
		}
	}
	return out, nil
}

type attribute struct {
	Key   string    `json:"key"`
	Value attrValue `json:"value"`
}

// attrValue is an OTLP attribute's value: a string, or a number or boolean, which a label is the text of.
type attrValue struct {
	StringValue string   `json:"stringValue"`
	IntValue    string   `json:"intValue"` // an int64, which JSON carries as a string
	DoubleValue *float64 `json:"doubleValue"`
	BoolValue   *bool    `json:"boolValue"`
}

// values are the attributes' values as text, by name.
func values(attrs []attribute) map[string]string {
	out := make(map[string]string, len(attrs))
	for _, a := range attrs {
		out[a.Key] = a.Value.String()
	}
	return out
}

func (v attrValue) String() string {
	switch {
	case v.IntValue != "":
		return v.IntValue
	case v.DoubleValue != nil:
		return strconv.FormatFloat(*v.DoubleValue, 'g', -1, 64)
	case v.BoolValue != nil:
		return strconv.FormatBool(*v.BoolValue)
	}
	return v.StringValue
}

func unixMilli(s string) time.Time {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.UnixMilli(n)
}

func unixNano(s string) time.Time {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(0, n)
}

func timeRange(start, end time.Time) url.Values {
	q := url.Values{}
	if !start.IsZero() {
		q.Set("start", strconv.FormatInt(start.Unix(), 10))
	}
	if !end.IsZero() {
		q.Set("end", strconv.FormatInt(end.Unix(), 10))
	}
	return q
}
