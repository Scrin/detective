package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/llm"
	"github.com/Scrin/detective/internal/logmine"
	"github.com/Scrin/detective/internal/promql"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/redact"
	"github.com/Scrin/detective/internal/source/alertmanager"
	"github.com/Scrin/detective/internal/source/tempo"
	"github.com/Scrin/detective/internal/stats"
)

// Tools are the read-only queries the model may make while triaging. Each clamps its time range and caps its
// output, and logs are read only from the configured scopes.
type Tools struct {
	Sources       detect.Sources
	Lines         detect.LineSource
	Scopes        []config.Scope
	Tempo         *tempo.Client
	Alertmanagers []*alertmanager.Client
	// Catalogue lists the metrics that exist; without it, the metrics source does when it can.
	Catalogue MetricCatalogue
	Now       func() time.Time
	Location  *time.Location
	// Redact masks the values of masked labels where a result lists them without naming the label at each; the
	// triager redacts the whole result after.
	Redact *redact.Redactor
}

// Limits on what one tool call returns.
const (
	toolMaxHours    = 24
	toolMaxSeries   = 20
	toolMaxPoints   = 30
	toolMaxLines    = 2000
	toolMaxPatterns = 15
	toolMaxTraces   = 10
	toolMaxAlerts   = 30
)

// toolLookback is how old a sample may be to count as a series' value now. A store repeats a series' last sample for
// five minutes; half of that still spans two scrapes a minute apart, or one of a target scraped every two.
const toolLookback = 150 * time.Second

// lookbackSource is a metrics source that can be asked for values no older than lookback. query.Metrics is one.
type lookbackSource interface {
	RangeLookback(ctx context.Context, q string, start, end time.Time, step, lookback time.Duration) ([]query.Series, error)
}

// Definitions describes the tools the model may call.
func (t *Tools) Definitions() []llm.Tool {
	var scopes []string
	for _, s := range t.Scopes {
		scopes = append(scopes, s.Name)
	}
	defs := []llm.Tool{
		tool("query_metrics", "Run a PromQL range query over the last hours, up to 24. Returns each series' labels, min, median, max and its values over time.",
			map[string]any{
				"query": map[string]any{"type": "string", "description": "PromQL"},
				"hours": map[string]any{"type": "number", "description": "how far back, 1 to 24; default 3"},
			}, "query"),
		tool("get_alerts", "List the alerts firing now, and what silences them.", map[string]any{}),
	}
	if t.catalogue() != nil {
		defs = append(defs, tool("list_metrics", "List the metrics that exist, by a word in their name, by label matchers, or both. Returns each metric's name and, for the first few, its labels with some of their values. Use it to find a metric and its labels before query_metrics.",
			map[string]any{
				"contains": map[string]any{"type": "string", "description": "a word in the metric's name, in any case, such as latency, memory or an exporter's prefix"},
				"labels":   map[string]any{"type": "string", "description": `label matchers the series must have, such as host="web1", job="node"`},
			}))
	}
	if t.Lines != nil && len(scopes) > 0 {
		defs = append(defs, tool("query_logs", "Read a log scope's lines over the last minutes, up to 360, optionally only lines containing a text. Returns the messages grouped into templates with counts, when they came and an example each.",
			map[string]any{
				"scope":    map[string]any{"type": "string", "enum": scopes},
				"contains": map[string]any{"type": "string", "description": "keep only lines containing this text"},
				"minutes":  map[string]any{"type": "number", "description": "how far back, 5 to 360; default 60"},
			}, "scope"))
	}
	if t.Tempo != nil {
		defs = append(defs,
			tool("search_traces", "Find traces with TraceQL over the last minutes, up to 360. Returns up to 10 with their root service, name and duration.",
				map[string]any{
					"query":   map[string]any{"type": "string", "description": `TraceQL, such as {resource.service.name="api" && status=error}`},
					"minutes": map[string]any{"type": "number", "description": "how far back, 5 to 360; default 60"},
				}, "query"),
			tool("get_trace_summary", "Summarise one trace: its services, error spans with their HTTP status and what went wrong, and slowest spans.",
				map[string]any{"trace_id": map[string]any{"type": "string"}}, "trace_id"))
	}
	return defs
}

func tool(name, description string, props map[string]any, required ...string) llm.Tool {
	params := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		params["required"] = required
	}
	return llm.Tool{Type: "function", Function: llm.ToolFunction{Name: name, Description: description, Parameters: params}}
}

// Call runs a tool. Its errors are for the model to read, so they say what to change.
func (t *Tools) Call(ctx context.Context, name string, raw json.RawMessage) (string, error) {
	var args struct {
		Query    string  `json:"query"`
		Hours    float64 `json:"hours"`
		Minutes  float64 `json:"minutes"`
		Scope    string  `json:"scope"`
		Contains string  `json:"contains"`
		TraceID  string  `json:"trace_id"`
		Labels   string  `json:"labels"`
	}
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &args); err != nil {
			return "", fmt.Errorf("the arguments aren't a JSON object of the tool's parameters: %w", err)
		}
	}
	switch name {
	case "query_metrics":
		return t.queryMetrics(ctx, args.Query, clamp(args.Hours, 1, toolMaxHours, 3))
	case "query_logs":
		return t.queryLogs(ctx, args.Scope, args.Contains, clamp(args.Minutes, 5, 360, 60))
	case "search_traces":
		return t.searchTraces(ctx, args.Query, clamp(args.Minutes, 5, 360, 60))
	case "get_trace_summary":
		return t.traceSummary(ctx, args.TraceID)
	case "get_alerts":
		return t.alerts(ctx)
	case "list_metrics":
		return t.listMetrics(ctx, args.Contains, args.Labels)
	}
	return "", fmt.Errorf("there's no tool %q", name)
}

func clamp(v, lo, hi, def float64) float64 {
	if v == 0 {
		return def
	}
	return min(max(v, lo), hi)
}

func (t *Tools) queryMetrics(ctx context.Context, q string, hours float64) (string, error) {
	if strings.TrimSpace(q) == "" || t.Sources.Metrics == nil {
		return "", errors.New("query is empty")
	}
	if promql.ReadsLogs(q) {
		return "", errors.New(t.notMetrics())
	}
	end := t.Now()
	start := end.Add(-time.Duration(hours * float64(time.Hour)))
	step := max(time.Minute, (end.Sub(start) / toolMaxPoints).Truncate(time.Minute))
	ss, err := t.Sources.Metrics.Range(ctx, q, start, end, step)
	if err != nil {
		return "", err
	}
	if len(ss) == 0 {
		if t.catalogue() != nil {
			return "no series: the metric or its labels may not exist; list_metrics shows which do", nil
		}
		return "no series", nil
	}
	dropRepeats(ctx, t.Sources.Metrics, ss, q, start, end, step)
	sort.Slice(ss, func(i, j int) bool { return peak(ss[i].Points) > peak(ss[j].Points) })
	total := len(ss)
	if total > toolMaxSeries {
		ss = ss[:toolMaxSeries]
	}
	last := start.Add(end.Sub(start) / step * step)
	var rows strings.Builder
	text := valueText(q, end, t.Location)
	for _, s := range ss {
		sorted := make([]float64, len(s.Points))
		for i, p := range s.Points {
			sorted[i] = p.V
		}
		slices.Sort(sorted)
		fmt.Fprintf(&rows, "{%s} min %s, median %s, max %s%s: %s\n", labelText(s.Labels), text(sorted[0]), text(stats.Median(sorted)),
			text(sorted[len(sorted)-1]), cover(s.Points[0].T, s.Points[len(s.Points)-1].T, start, last, step, t.Location), values(s.Points, start, last, step, text))
	}
	var b strings.Builder
	clock := clockOver(start, last, t.Location)
	fmt.Fprintf(&b, "%d series, values every %s from %s to %s", total, step, clock(start), clock(last))
	if strings.Contains(rows.String(), "×") {
		b.WriteString(", v×N for N steps in a row at v")
	}
	if strings.Contains(rows.String(), "–") {
		b.WriteString(", – where a series has none")
	}
	if total > toolMaxSeries {
		fmt.Fprintf(&b, "; the %d with the highest peaks", toolMaxSeries)
	}
	b.WriteString("\n")
	b.WriteString(rows.String())
	return b.String(), nil
}

// notMetrics tells the model why a log query wasn't run as PromQL, and which of the tools it has to use instead. The
// text is the same for every query, as it's also the error of the tool call's span.
func (t *Tools) notMetrics() string {
	msg := "not run: this is a log query, with a selector that names no metric, and query_metrics runs PromQL on metrics only"
	if t.Lines != nil && len(t.Scopes) > 0 {
		msg += "; for log lines, use query_logs"
	}
	msg += "; for a metric, put its name before the braces"
	if t.catalogue() != nil {
		msg += " (list_metrics shows which have those labels)"
	}
	return msg
}

// dropRepeats ends each series of ss, q's answer, at its last real sample, where the store repeated that sample
// after it: a target that went away while failing would read as failing for minutes more. A second query with a short
// lookback tells where that is. When it can't be asked, ss stays as it was.
func dropRepeats(ctx context.Context, src detect.Source, ss []query.Series, q string, start, end time.Time, step time.Duration) {
	ls, ok := src.(lookbackSource)
	if !ok {
		return
	}
	recent, err := ls.RangeLookback(ctx, q, start, end, step, toolLookback)
	if err != nil {
		return // the query layer logged and counted it
	}
	points, count := map[string][]query.Point{}, map[string]int{}
	for _, s := range recent {
		points[fmt.Sprint(s.Labels)] = s.Points
	}
	for _, s := range ss {
		count[fmt.Sprint(s.Labels)]++
	}
	for i, s := range ss {
		// Metrics of different names can have the same labels, and then which of recent's is which isn't known.
		if k := fmt.Sprint(s.Labels); count[k] == 1 {
			ss[i].Points = endAtSample(s.Points, points[k])
		}
	}
}

// endAtSample returns ps without the values at its end that aren't in recent, the same series with a short lookback.
// Values recent hasn't got earlier on mean the series is sampled more slowly than the lookback; then only a longer run
// of them at the end is dropped, as a shorter one may just be the wait for the next sample.
func endAtSample(ps, recent []query.Point) []query.Point {
	has := make(map[int64]bool, len(recent))
	for _, p := range recent {
		has[p.T.UnixNano()] = true
	}
	last, missing, usual := 0, 0, 0
	for i, p := range ps {
		if !has[p.T.UnixNano()] {
			missing++
			continue
		}
		last, missing, usual = i+1, 0, max(usual, missing)
	}
	if last == 0 || missing <= usual {
		return ps
	}
	return ps[:last]
}

// clockOver returns what writes a time between start and last: the time of day, with its date when they're on different
// days, as a day's range otherwise runs from a time to the same time.
func clockOver(start, last time.Time, loc *time.Location) func(time.Time) string {
	layout := "15:04"
	if start.In(loc).Format(time.DateOnly) != last.In(loc).Format(time.DateOnly) {
		layout = "2006-01-02 15:04"
	}
	return func(at time.Time) string { return at.In(loc).Format(layout) }
}

// cover says when a series' values begin or end, at from and to, when that's not with the range from start to last:
// when a target goes away, or its labels change, its series ends, and its last value isn't its value now.
func cover(from, to, start, last time.Time, step time.Duration, loc *time.Location) string {
	late, ended := from.Sub(start) >= step, last.Sub(to) >= step
	clock := clockOver(start, last, loc)
	switch {
	case late && ended:
		return fmt.Sprintf(", no value before %s or after %s", clock(from), clock(to))
	case late:
		return ", no value before " + clock(from)
	case ended:
		return ", no value after " + clock(to)
	}
	return ""
}

// values lists a series' value at each step from start to last, a dash where it has none. The list fills the range, so
// its last place is always the range's end: a series that ended in a 0 doesn't read as 0 now. Three or more of the
// same in a row are written once with their count, as a model that quotes a long row of them miscounts it. text writes
// one value.
func values(ps []query.Point, start, last time.Time, step time.Duration, text func(float64) string) string {
	at := slices.Repeat([]string{"–"}, int(last.Sub(start)/step)+1)
	for _, p := range ps {
		if i := int((p.T.Sub(start) + step/2) / step); i >= 0 && i < len(at) {
			at[i] = text(p.V)
		}
	}
	var out []string
	for i, n := 0, 0; i < len(at); i += n {
		for n = 1; i+n < len(at) && at[i+n] == at[i]; n++ {
		}
		if n < 3 {
			out = append(out, at[i:i+n]...)
			continue
		}
		out = append(out, fmt.Sprintf("%s×%d", at[i], n))
	}
	return strings.Join(out, " ")
}

func peak(ps []query.Point) float64 {
	m := 0.0
	for _, p := range ps {
		m = max(m, p.V)
	}
	return m
}

func (t *Tools) queryLogs(ctx context.Context, scope, contains string, minutes float64) (string, error) {
	i := slices.IndexFunc(t.Scopes, func(s config.Scope) bool { return s.Name == scope })
	if i < 0 {
		return "", fmt.Errorf("there's no scope %q", scope)
	}
	sel := t.Scopes[i].Logs
	if contains != "" {
		sel += " |= " + strconv.Quote(contains)
	}
	end := t.Now()
	start := end.Add(-time.Duration(minutes * float64(time.Minute)))
	lines, truncated, err := t.Lines.Lines(ctx, sel, start, end, toolMaxLines)
	if err != nil {
		return "", err
	}
	if len(lines) == 0 {
		return "no lines", nil
	}
	m := logmine.New()
	came := map[int][]time.Time{}
	example := map[int]string{}
	for _, l := range lines {
		c, _ := m.Add(logmine.Prepare(l.Line).Message)
		came[c.ID] = append(came[c.ID], l.T)
		if _, ok := example[c.ID]; !ok {
			example[c.ID] = trim(strings.TrimSpace(l.Line), 300)
		}
	}
	clusters := m.Clusters()
	sort.Slice(clusters, func(i, j int) bool { return len(came[clusters[i].ID]) > len(came[clusters[j].ID]) })
	var b strings.Builder
	clock := clockOver(start, end, t.Location)
	fmt.Fprintf(&b, "%d lines in the last %.0f minutes, from %s to %s %s", len(lines), minutes, clock(start), clock(end), end.In(t.Location).Format("MST"))
	if truncated {
		fmt.Fprintf(&b, " (only the first %d, up to %s; ask for fewer minutes to see later ones)", toolMaxLines,
			clock(lines[len(lines)-1].T))
	}
	fmt.Fprintf(&b, ", %d templates", len(clusters))
	if len(clusters) > toolMaxPatterns {
		fmt.Fprintf(&b, "; the %d most frequent", toolMaxPatterns)
		clusters = clusters[:toolMaxPatterns]
	}
	gap := max(time.Minute, (end.Sub(start) / 60).Truncate(time.Minute))
	fmt.Fprintf(&b, "; under each, when its lines came, in runs of lines at most %s apart:\n", gap)
	for _, c := range clusters {
		fmt.Fprintf(&b, "%d× %s\n   %s\n   e.g. %s\n", len(came[c.ID]), c.Template(), when(came[c.ID], gap, t.Location), example[c.ID])
	}
	return b.String(), nil
}

func (t *Tools) searchTraces(ctx context.Context, q string, minutes float64) (string, error) {
	end := t.Now()
	hits, err := t.Tempo.Search(ctx, q, end.Add(-time.Duration(minutes*float64(time.Minute))), end, toolMaxTraces)
	if err != nil {
		return "", err
	}
	if len(hits) == 0 {
		return "no traces", nil
	}
	var b strings.Builder
	for _, h := range hits {
		start := ""
		if n, err := strconv.ParseInt(h.StartUnixNano, 10, 64); err == nil {
			start = time.Unix(0, n).In(t.Location).Format("15:04:05")
		}
		fmt.Fprintf(&b, "%s at %s: %s %q, %d ms\n", h.TraceID, start, h.RootServiceName, h.RootTraceName, h.DurationMs)
	}
	return b.String(), nil
}

func (t *Tools) traceSummary(ctx context.Context, id string) (string, error) {
	spans, err := t.Tempo.Trace(ctx, id)
	if err != nil {
		return "", err
	}
	if len(spans) == 0 {
		return "the trace has no spans", nil
	}
	return summariseTrace(spans), nil
}

// summariseTrace is a trace's services, error spans with what went wrong in them, and slowest spans.
func summariseTrace(spans []tempo.Span) string {
	services := map[string]int{}
	var errs []string
	for _, s := range spans {
		services[s.Service]++
		if s.Error {
			line := fmt.Sprintf("%s %q", s.Service, s.Name)
			if s.HTTPStatus != "" {
				line += ", status " + s.HTTPStatus
			}
			if why := failedWhy(s); why != "" {
				line += ": " + why
			}
			errs = append(errs, line)
		}
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].End.Sub(spans[i].Start) > spans[j].End.Sub(spans[j].Start) })
	var b strings.Builder
	fmt.Fprintf(&b, "%d spans; services:", len(spans))
	names := make([]string, 0, len(services))
	for s := range services {
		names = append(names, s)
	}
	sort.Strings(names)
	for _, s := range names {
		fmt.Fprintf(&b, " %s (%d)", s, services[s])
	}
	fmt.Fprintf(&b, "\nerror spans: %d\n", len(errs))
	for _, e := range errs[:min(len(errs), 10)] {
		b.WriteString("  " + e + "\n")
	}
	b.WriteString("slowest spans:\n")
	for _, s := range spans[:min(len(spans), 5)] {
		fmt.Fprintf(&b, "  %s %q %s\n", s.Service, s.Name, s.End.Sub(s.Start).Round(time.Millisecond))
	}
	return b.String()
}

// failedWhy is what a failed span says went wrong: its status message, and what its error event adds to it.
func failedWhy(s tempo.Span) string {
	event := s.ErrorEvent
	if len(event) > operationText {
		event = strings.ToValidUTF8(event[:operationText], "") + "…"
	}
	switch {
	case s.StatusMessage == "" || strings.Contains(s.ErrorEvent, s.StatusMessage):
		return event
	case event == "" || strings.Contains(s.StatusMessage, event):
		return s.StatusMessage
	}
	return s.StatusMessage + " (" + event + ")"
}

func (t *Tools) alerts(ctx context.Context) (string, error) {
	for _, am := range t.Alertmanagers {
		alerts, err := am.Alerts(ctx)
		if err != nil {
			continue
		}
		if len(alerts) == 0 {
			return "no alerts", nil
		}
		var b strings.Builder
		for i, a := range alerts {
			if i == toolMaxAlerts {
				fmt.Fprintf(&b, "and %d more\n", len(alerts)-i)
				break
			}
			state := ""
			if a.Status != nil {
				state = a.Status.State
			}
			fmt.Fprintf(&b, "%s (%s, since %s): %s\n", a.Labels["alertname"], state, a.StartsAt.In(t.Location).Format("01-02 15:04"), labelText(a.Labels))
		}
		return b.String(), nil
	}
	return "", errors.New("no Alertmanager answered")
}
