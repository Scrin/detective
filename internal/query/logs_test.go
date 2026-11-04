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
	l.Observe = func(backend string, _ time.Duration, err error) {
		if backend == query.BackendLoki && err != nil {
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
