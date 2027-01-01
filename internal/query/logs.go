package query

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"

	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/source/loki"
)

// LogLine is one log line.
type LogLine struct {
	T      time.Time
	Labels map[string]string
	Line   string
}

// LokiQuerier is the part of the Loki client the query layer uses.
type LokiQuerier interface {
	MetricRange(ctx context.Context, query string, start, end time.Time, step time.Duration) ([]loki.MatrixSeries, error)
	Logs(ctx context.Context, query string, start, end time.Time, limit int) ([]loki.Stream, error)
}

// LokiLabeller is the part of Loki's client that lists a label's values.
type LokiLabeller interface {
	LabelValues(ctx context.Context, name, query string, start, end time.Time) ([]string, error)
}

// Logs runs LogQL one query at a time, because a wide Loki query fans out into many subqueries on the server.
type Logs struct {
	api LokiQuerier
	sem chan struct{}
	// MaxSpan caps the time one metric query covers.
	MaxSpan time.Duration
	// PageSize is the most lines one request asks for: Loki's default max_entries_limit_per_query.
	PageSize int
	// PageBytes is about how many bytes of lines one request asks for. Inside Loki a response crosses gRPC at about
	// twice that size, and over the 4 MiB gRPC default the request hangs until Loki's query timeout.
	PageBytes int
	// Observe, when set, is told about each request.
	Observe Observer
	// Log, when set, gets each request at TRACE, slow or failed ones and halved chunks and pages at DEBUG.
	Log *slog.Logger
	// Halved, when set, is told about each halving: chunk, a metric query's time range, or page, the lines a
	// request asks for, because Loki's answer was too big.
	Halved func(what string)
	// Pace, when set, has each request wait after it, for a history replay.
	Pace *Pace
	// Cache, when set, answers the requests it has kept and keeps the rest, for a history replay.
	Cache *Cache
}

const (
	// firstPage is the lines a read's first request asks for, before it knows how long the lines are.
	firstPage = 1000
	// minPage is the fewest lines a request asks for after failed requests halved the page.
	minPage = 100
	// lineOverhead is the bytes a line costs on top of its text: its timestamp and framing.
	lineOverhead = 32
)

// NewLogs returns a query layer over api.
func NewLogs(api LokiQuerier) *Logs {
	// Six-hour chunks: a day of a busy scope's log volume can outrun a 30-second timeout.
	return &Logs{api: api, sem: make(chan struct{}, 1), MaxSpan: 6 * time.Hour, PageSize: 5000, PageBytes: 1 << 20}
}

// LabelValues returns the values label has in the streams that match selector between start and end; in every stream
// when it's "".
func (l *Logs) LabelValues(ctx context.Context, label, selector string, start, end time.Time) ([]string, error) {
	api, ok := l.api.(LokiLabeller)
	if !ok {
		return nil, errors.New("this log source can't list a label's values")
	}
	q := label + " " + selector
	return cached(l.Cache, end, func() ([]string, error) {
		if err := l.acquire(ctx); err != nil {
			return nil, err
		}
		defer l.release()
		sctx, span := startSpan(ctx, BackendLoki, "label_values", q, start, end, 0)
		started := time.Now()
		vs, err := api.LabelValues(sctx, label, selector, start, end)
		l.Observe.observe(sctx, BackendLoki, "label_values", started, len(vs), err)
		endSpan(span, len(vs), err)
		took := time.Since(started)
		logRequest(sctx, l.Log, request{backend: BackendLoki, kind: "label_values", query: q, start: start, end: end, took: took, results: len(vs), err: err})
		_ = l.Pace.after(sctx, BackendLoki, took, err) // a context ended meanwhile fails the next request
		return vs, err
	}, BackendLoki, "label_values", q, start, end)
}

// Paced returns a query layer over the same source whose requests keep pace p, and wait their turn with l's.
func (l *Logs) Paced(p *Pace) *Logs {
	c := *l
	c.Pace = p
	return &c
}

func (l *Logs) acquire(ctx context.Context) error {
	select {
	case l.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *Logs) release() { <-l.sem }

// Range evaluates a LogQL metric query at every step from start to end inclusive, in chunks, like Metrics.Range. A
// chunk that times out or gets a server error is split in half and tried again, down to minRangeChunk: old data
// can be slow to read, and one slow chunk shouldn't cost the whole range.
func (l *Logs) Range(ctx context.Context, q string, start, end time.Time, step time.Duration) ([]Series, error) {
	if step <= 0 {
		return nil, fmt.Errorf("query: step must be positive, got %s", step)
	}
	span := l.MaxSpan / step * step
	merged := map[string]*Series{}
	for chunkStart := start; !chunkStart.After(end); chunkStart = chunkStart.Add(span + step) {
		chunkEnd := chunkStart.Add(span)
		if chunkEnd.After(end) {
			chunkEnd = end
		}
		if err := l.rangeChunk(ctx, q, chunkStart, chunkEnd, step, merged); err != nil {
			return nil, err
		}
	}
	keys := make([]string, 0, len(merged))
	for k := range merged {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]Series, 0, len(keys))
	for _, k := range keys {
		out = append(out, *merged[k])
	}
	return out, nil
}

// minRangeChunk is the shortest span a failing metric query chunk is split down to.
const minRangeChunk = 30 * time.Minute

// rangeChunk runs one chunk from start to end inclusive and adds its points to merged, halving it on a timeout or
// a server error.
func (l *Logs) rangeChunk(ctx context.Context, q string, start, end time.Time, step time.Duration, merged map[string]*Series) error {
	part, err := cached(l.Cache, end, func() ([]cachedSeries, error) { return l.rangeOnce(ctx, q, start, end, step) },
		BackendLoki, "range", q, start, end, step)
	if err != nil {
		half := end.Sub(start) / 2 / step * step
		if !tooBig(ctx, err) || half < minRangeChunk {
			return err
		}
		if l.Halved != nil {
			l.Halved("chunk")
		}
		if l.Log != nil {
			l.Log.Debug("query chunk halved", "backend", BackendLoki, "query", q, "from", start.UTC(), "to", end.UTC(), "span", half, "err", err)
		}
		mid := start.Add(half)
		if err := l.rangeChunk(ctx, q, start, mid, step, merged); err != nil {
			return err
		}
		return l.rangeChunk(ctx, q, mid.Add(step), end, step, merged)
	}
	for _, s := range part {
		s.mergeInto(merged)
	}
	return nil
}

// rangeOnce runs one chunk of a metric query.
func (l *Logs) rangeOnce(ctx context.Context, q string, start, end time.Time, step time.Duration) ([]cachedSeries, error) {
	if err := l.acquire(ctx); err != nil {
		return nil, err
	}
	defer l.release()
	// Loki's end is inclusive for metric queries, like Prometheus's.
	sctx, span := startSpan(ctx, BackendLoki, "range", q, start, end, step)
	started := time.Now()
	res, err := l.api.MetricRange(sctx, q, start, end, step)
	l.Observe.observe(sctx, BackendLoki, "range", started, len(res), err)
	endSpan(span, len(res), err)
	took := time.Since(started)
	logRequest(sctx, l.Log, request{
		backend: BackendLoki, kind: "range", query: q, start: start, end: end, step: step,
		took: took, results: len(res), err: err,
	})
	_ = l.Pace.after(sctx, BackendLoki, took, err) // a context ended meanwhile fails the next request
	if err != nil {
		return nil, err
	}
	out := make([]cachedSeries, 0, len(res))
	for _, ms := range res {
		points := make([]Point, 0, len(ms.Values))
		for _, v := range ms.Values {
			t, ok1 := v[0].(float64)
			str, ok2 := v[1].(string)
			if !ok1 || !ok2 {
				continue
			}
			x, err := strconv.ParseFloat(str, 64)
			if err != nil {
				continue
			}
			points = append(points, Point{T: time.Unix(0, int64(t*1e9)).Round(time.Millisecond), V: x})
		}
		out = append(out, newCachedSeries(seriesKey(ms.Metric), ms.Metric, points))
	}
	return out, nil
}

// Lines returns the lines matching selector from start up to end, oldest first, paging through Loki's limit. It
// stops after limit lines and reports whether it did.
//
// Pages are sized by bytes, from the lines seen so far. A page that fails with a timeout or a server error is asked
// for again at half the size, because that is how Loki fails when a response is too big to pass between its parts.
func (l *Logs) Lines(ctx context.Context, selector string, start, end time.Time, limit int) (lines []LogLine, truncated bool, err error) {
	cur := start
	size, ceiling := min(firstPage, l.PageSize), l.PageSize
	for cur.Before(end) {
		page := min(size, limit-len(lines))
		streams, err := cached(l.Cache, end, func() ([]loki.Stream, error) { return l.page(ctx, selector, cur, end, page) },
			BackendLoki, "logs", selector, cur, end, page)
		if err != nil {
			if !tooBig(ctx, err) || page <= minPage {
				return nil, false, err
			}
			ceiling = max(minPage, page/2)
			size = ceiling
			if l.Halved != nil {
				l.Halved("page")
			}
			if l.Log != nil {
				l.Log.Debug("log page halved", "query", selector, "lines_per_page", size, "err", err)
			}
			continue
		}
		var got []LogLine
		textBytes := 0
		for _, st := range streams {
			for _, v := range st.Values {
				ns, err := strconv.ParseInt(v[0], 10, 64)
				if err != nil {
					continue
				}
				got = append(got, LogLine{T: time.Unix(0, ns), Labels: st.Labels, Line: withoutColours(v[1])})
				textBytes += len(v[1]) + lineOverhead
			}
		}
		sort.SliceStable(got, func(i, j int) bool { return got[i].T.Before(got[j].T) })
		lines = append(lines, got...)
		if len(got) < page {
			return lines, false, nil
		}
		size = min(max(minPage, l.PageBytes/max(1, textBytes/len(got))), ceiling)
		if len(lines) >= limit {
			return lines, true, nil
		}
		// The next page starts after the newest line of this one. Lines sharing that exact nanosecond in the next
		// page are rare, and losing one costs nothing here.
		cur = got[len(got)-1].T.Add(time.Nanosecond)
	}
	return lines, false, nil
}

// colourRE is a terminal's escape sequence for a colour or a style, such as ESC[31m.
var colourRE = regexp.MustCompile("\x1b\\[[0-9;:]*m")

// withoutColours returns a line without the colours some programs write even when no terminal reads them. They stick to
// the words they colour, so a level or an error word wouldn't be read as one.
func withoutColours(line string) string {
	if !strings.Contains(line, "\x1b[") {
		return line
	}
	return colourRE.ReplaceAllString(line, "")
}

// page asks for up to limit lines matching selector from start up to end.
func (l *Logs) page(ctx context.Context, selector string, start, end time.Time, limit int) ([]loki.Stream, error) {
	if err := l.acquire(ctx); err != nil {
		return nil, err
	}
	defer l.release()
	sctx, span := startSpan(ctx, BackendLoki, "logs", selector, start, end, 0)
	span.SetAttributes(attribute.Int("detective.query.limit", limit))
	started := time.Now()
	streams, err := l.api.Logs(sctx, selector, start, end, limit)
	n := 0
	for _, st := range streams {
		n += len(st.Values)
	}
	l.Observe.observe(sctx, BackendLoki, "logs", started, n, err)
	endSpan(span, n, err)
	took := time.Since(started)
	logRequest(sctx, l.Log, request{backend: BackendLoki, kind: "logs", query: selector, start: start, end: end, took: took, results: n, err: err})
	_ = l.Pace.after(sctx, BackendLoki, took, err) // a context ended meanwhile fails the next request
	return streams, err
}

// tooBig reports whether a failed request may succeed when smaller: a timeout or a server error, rather than a
// refused query or the caller giving up.
func tooBig(ctx context.Context, err error) bool {
	if ctx.Err() != nil || errors.Is(err, errCache) {
		return false
	}
	if _, ok := errors.AsType[*conn.DecodeError](err); ok {
		return false
	}
	code := conn.StatusCode(err)
	return code == 0 || code >= 500
}

func seriesKey(labels map[string]string) string {
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k + "=" + labels[k] + ",")
	}
	return b.String()
}
