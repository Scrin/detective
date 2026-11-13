// Package links builds links into Grafana for the web UI: Explore on a signal's query or its entity's logs, and
// Tempo on a triage's trace. It finds the datasource each link opens in, from the configuration or Grafana's API.
package links

import (
	"bytes"
	"encoding/json"
	"net/url"
	"strconv"
	"time"

	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/promql"
)

// Link names.
const (
	// Query opens a signal's query, narrowed to the signal's series.
	Query = "query"
	// Logs opens the log streams of a signal's entity.
	Logs = "logs"
)

const (
	// before and after widen a signal's time in Explore, to show what led up to it and how it ended.
	before = time.Hour
	after  = 30 * time.Minute
	// traceAfter is how long after a finding's start its triage may run, for the trace's time range.
	traceAfter = 24 * time.Hour
)

// Link is one link into Grafana.
type Link struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

// Links are where a finding's details open in Grafana.
type Links struct {
	// Signals holds each signal's links, in the candidate's order.
	Signals [][]Link `json:"signals"`
	// Trace opens the triage's trace.
	Trace string `json:"trace,omitempty"`
}

// Builder builds links into one Grafana org. A nil Builder builds none.
type Builder struct {
	base *url.URL
	org  int64
	ds   map[string]Datasource
}

// NewBuilder returns a Builder for the Grafana at base, in org, with a datasource for each source that has one.
func NewBuilder(base *url.URL, org int64, found []Datasource) *Builder {
	b := &Builder{base: base, org: org, ds: map[string]Datasource{}}
	for _, d := range found {
		b.ds[d.Source] = d
	}
	return b
}

// Signals returns the links for each of a candidate's signals, in order, as of now. A signal without an end in a
// candidate that ended takes the candidate's end.
func (b *Builder) Signals(ss []detect.Signal, candidateEnd, now time.Time) [][]Link {
	out := make([][]Link, len(ss))
	for i, s := range ss {
		if s.End.IsZero() {
			s.End = candidateEnd
		}
		out[i] = b.Signal(s, now)
	}
	return out
}

// Signal returns a signal's links: its query narrowed to its series, and, for a log signal, its entity's streams.
// Explore shows from an hour before the signal to half an hour after it ended, or to now while it's active.
func (b *Builder) Signal(s detect.Signal, now time.Time) []Link {
	out := []Link{}
	if b == nil {
		return out
	}
	from, to := s.Start.Add(-before), now
	if !s.End.IsZero() && s.End.Add(after).Before(now) {
		to = s.End.Add(after)
	}
	switch s.Source {
	case inventory.SourceMetrics:
		if ds, ok := b.ds[conn.Prometheus]; ok && s.Query != "" {
			q, _ := promql.Narrow(s.Query, s.Labels)
			out = append(out, Link{Query, b.explore(ds, map[string]any{"expr": q}, from, to)})
		}
	case inventory.SourceLoki:
		ds, ok := b.ds[conn.Loki]
		if !ok {
			break
		}
		streams := s.Entity.Labels()
		for k, v := range streams {
			if v == "" {
				delete(streams, k) // a label the entity lacks: no matcher
			}
		}
		if s.Query != "" {
			q, _ := promql.NarrowLogQL(s.Query, streams)
			out = append(out, Link{Query, b.explore(ds, map[string]any{"expr": q, "queryType": "range"}, from, to)})
		}
		if sel, ok := promql.StreamSelector(streams); ok {
			out = append(out, Link{Logs, b.explore(ds, map[string]any{"expr": sel, "queryType": "range"}, from, to)})
		}
	}
	return out
}

// Trace returns the link to a trace whose work started at or after start, or "" without a Tempo datasource.
func (b *Builder) Trace(id string, start, now time.Time) string {
	ds, ok := b.datasource(conn.Tempo)
	if !ok || id == "" {
		return ""
	}
	to := start.Add(traceAfter)
	if to.After(now) {
		to = now
	}
	return b.explore(ds, map[string]any{"queryType": "traceql", "query": id}, start.Add(-before), to)
}

func (b *Builder) datasource(source string) (Datasource, bool) {
	if b == nil {
		return Datasource{}, false
	}
	ds, ok := b.ds[source]
	return ds, ok
}

// explore is Explore's URL for one query over from to to, in the format Grafana 10 and later read.
func (b *Builder) explore(ds Datasource, query map[string]any, from, to time.Time) string {
	query["refId"] = "A"
	query["datasource"] = map[string]string{"type": ds.Type, "uid": ds.UID}
	pane := map[string]any{
		"datasource": ds.UID,
		"queries":    []any{query},
		"range":      map[string]string{"from": ms(from), "to": ms(to)},
	}
	var panes bytes.Buffer
	enc := json.NewEncoder(&panes)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(map[string]any{"a": pane})
	v := url.Values{}
	v.Set("schemaVersion", "1")
	v.Set("panes", string(bytes.TrimSpace(panes.Bytes())))
	v.Set("orgId", strconv.FormatInt(b.org, 10))
	u := b.base.JoinPath("explore")
	u.RawQuery = v.Encode()
	return u.String()
}

func ms(t time.Time) string { return strconv.FormatInt(t.UnixMilli(), 10) }
