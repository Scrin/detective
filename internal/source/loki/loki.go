// Package loki is a thin client for the Loki HTTP API. Loki's own Go module is AGPL and heavy, so it isn't used.
package loki

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"time"

	"github.com/Scrin/detective/internal/conn"
)

// Client reads from Loki.
type Client struct {
	ep *conn.Endpoint
}

// New returns a client for the Loki API at ep.
func New(ep *conn.Endpoint) *Client { return &Client{ep: ep} }

// BuildInfo is Loki's version information.
type BuildInfo struct {
	Version  string `json:"version"`
	Revision string `json:"revision"`
}

// BuildInfo returns Loki's version.
func (c *Client) BuildInfo(ctx context.Context) (BuildInfo, error) {
	var bi BuildInfo
	err := c.ep.GetJSON(ctx, "/loki/api/v1/status/buildinfo", nil, &bi)
	return bi, err
}

type stringsResponse struct {
	Status string   `json:"status"`
	Data   []string `json:"data"`
}

// Labels returns the label names seen between start and end.
func (c *Client) Labels(ctx context.Context, start, end time.Time) ([]string, error) {
	var r stringsResponse
	err := c.ep.GetJSON(ctx, "/loki/api/v1/labels", timeRange(start, end), &r)
	return r.Data, err
}

// LabelValues returns the values of label name seen between start and end, optionally limited to streams matching query.
func (c *Client) LabelValues(ctx context.Context, name, query string, start, end time.Time) ([]string, error) {
	q := timeRange(start, end)
	if query != "" {
		q.Set("query", query)
	}
	var r stringsResponse
	err := c.ep.GetJSON(ctx, "/loki/api/v1/label/"+url.PathEscape(name)+"/values", q, &r)
	return r.Data, err
}

// Series returns the label sets of streams matching any of matchers between start and end.
func (c *Client) Series(ctx context.Context, matchers []string, start, end time.Time) ([]map[string]string, error) {
	q := timeRange(start, end)
	for _, m := range matchers {
		q.Add("match[]", m)
	}
	var r struct {
		Data []map[string]string `json:"data"`
	}
	err := c.ep.GetJSON(ctx, "/loki/api/v1/series", q, &r)
	return r.Data, err
}

// IndexStats summarises what a query would read.
type IndexStats struct {
	Streams int64 `json:"streams"`
	Chunks  int64 `json:"chunks"`
	Entries int64 `json:"entries"`
	Bytes   int64 `json:"bytes"`
}

// IndexStats returns index statistics for query between start and end.
func (c *Client) IndexStats(ctx context.Context, query string, start, end time.Time) (IndexStats, error) {
	q := timeRange(start, end)
	q.Set("query", query)
	var s IndexStats
	err := c.ep.GetJSON(ctx, "/loki/api/v1/index/stats", q, &s)
	return s, err
}

// Volume is the ingested bytes of one label combination.
type Volume struct {
	Labels map[string]string
	Bytes  float64
}

// Volume returns ingested bytes for streams matching query between start and end, aggregated by targetLabels.
// It needs volume_enabled in Loki's limits.
func (c *Client) Volume(ctx context.Context, query string, start, end time.Time, targetLabels []string) ([]Volume, error) {
	q := timeRange(start, end)
	q.Set("query", query)
	q.Set("aggregateBy", "series")
	for _, l := range targetLabels {
		q.Add("targetLabels", l)
	}
	var r struct {
		Data struct {
			Result []struct {
				Metric map[string]string `json:"metric"`
				Value  [2]any            `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := c.ep.GetJSON(ctx, "/loki/api/v1/index/volume", q, &r); err != nil {
		return nil, err
	}
	out := make([]Volume, 0, len(r.Data.Result))
	for _, s := range r.Data.Result {
		v := Volume{Labels: s.Metric}
		if str, ok := s.Value[1].(string); ok {
			v.Bytes, _ = strconv.ParseFloat(str, 64)
		}
		out = append(out, v)
	}
	return out, nil
}

// Patterns queries the pattern ingester. It needs the pattern ingester enabled in Loki; otherwise Loki answers 404.
func (c *Client) Patterns(ctx context.Context, query string, start, end time.Time) error {
	q := timeRange(start, end)
	q.Set("query", query)
	return c.ep.GetJSON(ctx, "/loki/api/v1/patterns", q, nil)
}

// MatrixSeries is one series of a metric query's result. Each value is a Unix time in seconds and a number as text.
type MatrixSeries struct {
	Metric map[string]string `json:"metric"`
	Values [][2]any          `json:"values"`
}

// Stream is one stream of a log query's result. Each value is a Unix time in nanoseconds and the line, both as text.
type Stream struct {
	Labels map[string]string `json:"stream"`
	Values [][2]string       `json:"values"`
}

type queryResponse[T any] struct {
	Data struct {
		ResultType string `json:"resultType"`
		Result     []T    `json:"result"`
	} `json:"data"`
}

// MetricRange evaluates a LogQL metric query at each step from start to end.
func (c *Client) MetricRange(ctx context.Context, query string, start, end time.Time, step time.Duration) ([]MatrixSeries, error) {
	q := timeRange(start, end)
	q.Set("query", query)
	q.Set("step", strconv.FormatFloat(step.Seconds(), 'f', -1, 64))
	var r queryResponse[MatrixSeries]
	if err := c.ep.GetJSON(ctx, "/loki/api/v1/query_range", q, &r); err != nil {
		return nil, err
	}
	if r.Data.ResultType != "matrix" {
		return nil, fmt.Errorf("loki: expected a matrix, got %q; is the query a metric query?", r.Data.ResultType)
	}
	return r.Data.Result, nil
}

// Logs returns up to limit lines matching query from start up to end, oldest first within each stream.
func (c *Client) Logs(ctx context.Context, query string, start, end time.Time, limit int) ([]Stream, error) {
	q := timeRange(start, end)
	q.Set("query", query)
	q.Set("limit", strconv.Itoa(limit))
	q.Set("direction", "forward")
	var r queryResponse[Stream]
	if err := c.ep.GetJSON(ctx, "/loki/api/v1/query_range", q, &r); err != nil {
		return nil, err
	}
	if r.Data.ResultType != "streams" {
		return nil, fmt.Errorf("loki: expected streams, got %q; is the query a log query?", r.Data.ResultType)
	}
	return r.Data.Result, nil
}

func timeRange(start, end time.Time) url.Values {
	q := url.Values{}
	if !start.IsZero() {
		q.Set("start", strconv.FormatInt(start.UnixNano(), 10))
	}
	if !end.IsZero() {
		q.Set("end", strconv.FormatInt(end.UnixNano(), 10))
	}
	return q
}
