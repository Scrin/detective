// Package inject is the anomaly injector: a synthetic stack whose metrics and logs are functions of time with
// scheduled faults. It answers the same queries as the metrics store and Loki, so the whole pipeline runs against it
// deterministically, without a network, for the evaluation scenarios.
package inject

import (
	"context"
	"fmt"
	"hash/fnv"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/Scrin/detective/internal/alerts"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/query"
)

// Series is a synthetic metric series. F returns false where the series has no sample.
type Series struct {
	Labels map[string]string
	F      func(t time.Time) (float64, bool)
}

// Stream is a synthetic log stream: Rate lines a minute, each written by Line.
type Stream struct {
	Labels map[string]string
	Rate   func(t time.Time) float64
	// Line writes the stream's i-th line of the minute starting at m.
	Line func(m time.Time, i int) string
}

// World is a synthetic stack. Metric queries are answered from Metrics by the query's text, so scenarios use
// signals whose PromQL is a plain name. LogQL volume queries are answered from Streams.
type World struct {
	Metrics map[string][]Series
	Streams []Stream
	// Alerts are the alerts the stack's own rules fired, each from its start to its end, as Alertmanager would send
	// them to Detective's webhook; AlertsMaxPerDay is alerts.max_per_day for them, 0 the default.
	Alerts          []alerts.Alert
	AlertsMaxPerDay int
	// TraceErrors are the error spans where failures start, as the trace detector's query counts them in Tempo.
	// TracesOpen is when the detector's signals may open candidates, as detect.traces.open; the zero value is never.
	TraceErrors []TraceError
	TracesOpen  config.DetectTracesOpen
}

// TraceError is N error spans of one kind in the minute starting at At, on Service: a failing span Name, and its
// status message.
type TraceError struct {
	At                     time.Time
	Service, Name, Message string
	N                      float64
}

// Range answers a range query: a metric by name, or a log-volume LogQL query over the streams.
func (w *World) Range(_ context.Context, q string, start, end time.Time, step time.Duration) ([]query.Series, error) {
	if strings.HasPrefix(q, "count(") {
		return []query.Series{{Points: []query.Point{{T: start, V: 1}}}}, nil
	}
	if m := volumeRE.FindStringSubmatch(q); m != nil {
		window, err := time.ParseDuration(m[2])
		if err != nil {
			return nil, err
		}
		return w.volume(strings.Split(m[1], ", "), window, start, end, step), nil
	}
	var out []query.Series
	for _, s := range w.Metrics[q] {
		qs := query.Series{Labels: s.Labels}
		for t := start; !t.After(end); t = t.Add(step) {
			if v, ok := s.F(t); ok {
				qs.Points = append(qs.Points, query.Point{T: t, V: v})
			}
		}
		if len(qs.Points) > 0 {
			out = append(out, qs)
		}
	}
	return out, nil
}

// volumeRE matches the log-volume query detect.ScopeSignals writes.
var volumeRE = regexp.MustCompile(`^sum by \(([^)]*)\) \(rate\(\{.*\}\[(\w+)\]\)\)$`)

// volume is lines a second over each window, summed by the given labels.
func (w *World) volume(by []string, window time.Duration, start, end time.Time, step time.Duration) []query.Series {
	groups := map[string]*query.Series{}
	for t := start; !t.After(end); t = t.Add(step) {
		sums := map[string]float64{}
		labels := map[string]map[string]string{}
		for _, s := range w.Streams {
			n := 0.0
			for m := t.Add(-window).Truncate(time.Minute); m.Before(t); m = m.Add(time.Minute) {
				n += math.Round(s.Rate(m))
			}
			l := map[string]string{}
			for _, k := range by {
				if v := s.Labels[k]; v != "" {
					l[k] = v
				}
			}
			// Loki returns no sample for a group without lines, rather than zero.
			if n == 0 {
				continue
			}
			key := fmt.Sprint(l)
			sums[key] += n / window.Seconds()
			labels[key] = l
		}
		for key, v := range sums {
			g := groups[key]
			if g == nil {
				g = &query.Series{Labels: labels[key]}
				groups[key] = g
			}
			g.Points = append(g.Points, query.Point{T: t, V: v})
		}
	}
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]query.Series, 0, len(keys))
	for _, k := range keys {
		out = append(out, *groups[k])
	}
	return out
}

// Lines returns the streams' lines from start up to end, oldest first.
func (w *World) Lines(_ context.Context, _ string, start, end time.Time, limit int) ([]query.LogLine, bool, error) {
	var out []query.LogLine
	for m := start.Truncate(time.Minute); m.Before(end); m = m.Add(time.Minute) {
		for _, s := range w.Streams {
			n := int(math.Round(s.Rate(m)))
			for i := range n {
				t := m.Add(time.Duration(i) * time.Minute / time.Duration(n))
				if t.Before(start) || !t.Before(end) {
					continue
				}
				out = append(out, query.LogLine{T: t, Labels: s.Labels, Line: s.Line(m, i)})
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].T.Before(out[j].T) })
	if len(out) > limit {
		return out[:limit], true, nil
	}
	return out, false, nil
}

// Noise is deterministic in t and key, between -0.5 and 0.5.
func Noise(t time.Time, key string) float64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	_, _ = h.Write([]byte(t.UTC().Format(time.RFC3339)))
	return float64(h.Sum64()%10000)/10000 - 0.5
}

// Daily is a level with a daily cycle peaking in the afternoon, local time, plus noise.
func Daily(t time.Time, loc *time.Location, level, swing float64, key string) float64 {
	l := t.In(loc)
	hour := float64(l.Hour()) + float64(l.Minute())/60
	return level + swing*math.Sin((hour-9)/24*2*math.Pi) + level*0.05*Noise(t, key)
}
