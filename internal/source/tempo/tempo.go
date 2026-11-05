// Package tempo is a thin client for the Tempo HTTP API. Tempo's own Go module is AGPL and heavy, so it isn't used.
package tempo

import (
	"context"
	"net/url"
	"strconv"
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

// MetricsQueryRange runs a TraceQL metrics query. It needs TraceQL metrics enabled in Tempo.
func (c *Client) MetricsQueryRange(ctx context.Context, query string, start, end time.Time, step time.Duration) error {
	q := timeRange(start, end)
	q.Set("q", query)
	q.Set("step", step.String())
	return c.ep.GetJSON(ctx, "/api/metrics/query_range", q, nil)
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
				out = append(out, Span{
					Service: service, Name: sp.Name, Start: unixNano(sp.StartTimeUnixNano), End: unixNano(sp.EndTimeUnixNano),
					Error: sp.Status.Code == "STATUS_CODE_ERROR", StatusMessage: sp.Status.Message,
				})
			}
		}
	}
	return out, nil
}

type attribute struct {
	Key   string `json:"key"`
	Value struct {
		StringValue string `json:"stringValue"`
	} `json:"value"`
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
