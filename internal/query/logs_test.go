package query_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/source/loki"
)

// sized serves lines a second apart from start, and fails a request whose lines add up to more than maxBytes, the
// way Loki hangs on a response too big to pass between its parts.
type sized struct {
	start    time.Time
	n        int
	line     string
	maxBytes int
	fail     error
	limits   []int
}

func (s *sized) MetricRange(context.Context, string, time.Time, time.Time, time.Duration) ([]loki.MatrixSeries, error) {
	return nil, nil
}

func (s *sized) Logs(_ context.Context, _ string, start, end time.Time, limit int) ([]loki.Stream, error) {
	s.limits = append(s.limits, limit)
	st := loki.Stream{Labels: map[string]string{"job": "a"}}
	for i := range s.n {
		t := s.start.Add(time.Duration(i) * time.Second)
		if t.Before(start) || !t.Before(end) {
			continue
		}
		if len(st.Values) == limit {
			break
		}
		st.Values = append(st.Values, [2]string{strconv.FormatInt(t.UnixNano(), 10), s.line})
	}
	if len(st.Values)*len(s.line) > s.maxBytes {
		return nil, s.fail
	}
	return []loki.Stream{st}, nil
}

func TestLinesSizesPagesByBytes(t *testing.T) {
	start := time.Unix(1_000_000, 0)
	api := &sized{start: start, n: 3000, line: strings.Repeat("x", 2000), maxBytes: 1_500_000, fail: context.DeadlineExceeded}
	l := query.NewLogs(api)
	var halved []string
	l.Halved = func(what string) { halved = append(halved, what) }
	got, truncated, err := l.Lines(context.Background(), `{job="a"}`, start, start.Add(time.Hour), 10000)
	if err != nil {
		t.Fatal(err)
	}
	if truncated || len(got) != 3000 {
		t.Fatalf("got %d lines (truncated %v), want 3000", len(got), truncated)
	}
	for i := 1; i < len(got); i++ {
		if !got[i].T.After(got[i-1].T) {
			t.Fatalf("line %d at %s isn't after line %d at %s", i, got[i].T, i-1, got[i-1].T)
		}
	}
	// 2000-byte lines: a 1000-line first page fails at 2 MB, and later pages stay at the 500 that worked.
	if api.limits[0] != 1000 || api.limits[1] != 500 {
		t.Errorf("limits = %v, want 1000 then 500", api.limits)
	}
	for _, n := range api.limits[2:] {
		if n > 500 {
			t.Errorf("limits = %v, asked for more than the 500 that worked", api.limits)
		}
	}
	if !slices.Equal(halved, []string{"page"}) {
		t.Errorf("halved %q, want the page once", halved)
	}
}

// Colours would stick to the words they colour: "31mERR" isn't the word ERR.
func TestLinesWithoutColours(t *testing.T) {
	start := time.Unix(1_000_000, 0)
	for raw, want := range map[string]string{
		"\x1b[90m10:00AM\x1b[0m \x1b[31mERR\x1b[0m \x1b[1mfailed to send\x1b[0m \x1b[38;5;208merror=\x1b[0mtimeout": "10:00AM ERR failed to send error=timeout",
		"array[31m] stays": "array[31m] stays",
	} {
		api := &sized{start: start, n: 1, line: raw, maxBytes: 1000}
		got, _, err := query.NewLogs(api).Lines(context.Background(), `{job="a"}`, start, start.Add(time.Minute), 10)
		if err != nil || len(got) != 1 {
			t.Fatalf("got %d lines, err %v", len(got), err)
		}
		if got[0].Line != want {
			t.Errorf("line = %q, want %q", got[0].Line, want)
		}
	}
}

func TestLinesGivesUpOnRefusedQuery(t *testing.T) {
	start := time.Unix(1_000_000, 0)
	refused := &conn.HTTPError{URL: "https://loki.example.com", StatusCode: http.StatusBadRequest}
	api := &sized{start: start, n: 10, line: "x", maxBytes: 0, fail: refused}
	_, _, err := query.NewLogs(api).Lines(context.Background(), `{job="a"}`, start, start.Add(time.Hour), 10000)
	if !errors.Is(err, refused) {
		t.Fatalf("err = %v, want the 400", err)
	}
	if len(api.limits) != 1 {
		t.Errorf("asked %d times, want once: a refused query isn't retried", len(api.limits))
	}
}

func TestLinesStopsHalvingAtMinimum(t *testing.T) {
	start := time.Unix(1_000_000, 0)
	api := &sized{start: start, n: 1000, line: "x", maxBytes: 0, fail: context.DeadlineExceeded}
	l := query.NewLogs(api)
	failed := 0
	l.Observe = func(_ context.Context, r query.Request) {
		if r.Backend == query.BackendLoki && r.Kind == "logs" && r.Err != nil {
			failed++
		}
	}
	_, _, err := l.Lines(context.Background(), `{job="a"}`, start, start.Add(time.Hour), 10000)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the timeout", err)
	}
	if failed != 5 {
		t.Errorf("observed %d failed requests, want 5", failed)
	}
	if want := []int{1000, 500, 250, 125, 100}; !slices.Equal(api.limits, want) {
		t.Errorf("limits = %v, want %v", api.limits, want)
	}
}

// slow answers metric queries over at most limit, with one series valued at each step's Unix time, and times out
// on longer ones, as Loki does reading old data.
type slow struct {
	limit time.Duration
	spans []time.Duration
}

func (s *slow) MetricRange(_ context.Context, _ string, start, end time.Time, step time.Duration) ([]loki.MatrixSeries, error) {
	s.spans = append(s.spans, end.Sub(start))
	if end.Sub(start) > s.limit {
		return nil, context.DeadlineExceeded
	}
	ms := loki.MatrixSeries{Metric: map[string]string{"job": "a"}}
	for t := start; !t.After(end); t = t.Add(step) {
		ms.Values = append(ms.Values, [2]any{float64(t.Unix()), strconv.FormatInt(t.Unix(), 10)})
	}
	return []loki.MatrixSeries{ms}, nil
}

func (s *slow) Logs(context.Context, string, time.Time, time.Time, int) ([]loki.Stream, error) {
	return nil, nil
}

func TestRangeHalvesSlowChunks(t *testing.T) {
	start := time.Unix(1_800_000_000, 0)
	api := &slow{limit: 2 * time.Hour}
	l := query.NewLogs(api)
	halved := 0
	l.Halved = func(what string) {
		if what == "chunk" {
			halved++
		}
	}
	got, err := l.Range(context.Background(), `sum(rate({job="a"}[5m]))`, start, start.Add(12*time.Hour), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if halved == 0 {
		t.Error("chunks halved without being counted")
	}
	if len(got) != 1 || len(got[0].Points) != 12*12+1 {
		t.Fatalf("got %d series, %d points; want every step from start to end once", len(got), len(got[0].Points))
	}
	for i, p := range got[0].Points {
		if want := start.Add(time.Duration(i) * 5 * time.Minute); !p.T.Equal(want) {
			t.Fatalf("point %d at %s, want %s", i, p.T, want)
		}
	}
	// Nothing short enough works: the error comes back.
	api = &slow{limit: 10 * time.Minute}
	if _, err := query.NewLogs(api).Range(context.Background(), `x`, start, start.Add(6*time.Hour), 5*time.Minute); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want the timeout once chunks can't shrink further", err)
	}
	for _, s := range api.spans {
		if s < 30*time.Minute {
			t.Errorf("tried a %s chunk; the shortest is 30m", s)
		}
	}
}
