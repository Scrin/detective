package query_test

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/query"
)

// TestCacheRereadsNothing: a second replay of the same period over the same cache asks the backends nothing and gets
// the same answers: metric ranges, the catalogue, Loki's metric ranges, log lines and label values.
func TestCacheRereadsNothing(t *testing.T) {
	dir := t.TempDir()
	start := time.Unix(1_800_000_000, 0)
	end := start.Add(250 * time.Minute)
	settled := end.Add(time.Hour)
	type answers struct {
		Series  []query.Series
		Names   []string
		Sets    []map[string]string
		More    bool
		Logged  []query.Series
		Lines   []query.LogLine
		Labels  []string
		Metrics *counting
		Loki    *sized
	}
	replay := func() answers {
		t.Helper()
		mc, err := query.NewCache(dir, "https://mimir.example.com", settled)
		if err != nil {
			t.Fatal(err)
		}
		lc, err := query.NewCache(dir, "https://loki.example.com", settled)
		if err != nil {
			t.Fatal(err)
		}
		var a answers
		a.Metrics = &counting{}
		m := query.NewMetrics(a.Metrics, 2)
		m.MaxPoints, m.Cache = 100, mc
		if a.Series, err = m.Range(context.Background(), "x", start, end, time.Minute); err != nil {
			t.Fatal(err)
		}
		cat := &catalogue{}
		mm := query.NewMetrics(cat, 1)
		mm.Cache = mc
		if a.Names, err = mm.Names(context.Background(), []string{"{job=\"a\"}"}, start, end); err != nil {
			t.Fatal(err)
		}
		if a.Sets, a.More, err = mm.SeriesLabels(context.Background(), []string{"up"}, start, end); err != nil {
			t.Fatal(err)
		}
		a.Loki = &sized{start: start, n: 500, line: "a line", maxBytes: 1 << 30}
		l := query.NewLogs(&labelled{a.Loki})
		l.Cache = lc
		if a.Lines, _, err = l.Lines(context.Background(), `{job="a"}`, start, end, 10_000); err != nil {
			t.Fatal(err)
		}
		if a.Labels, err = l.LabelValues(context.Background(), "job", "", start, end); err != nil {
			t.Fatal(err)
		}
		sl := query.NewLogs(&slow{limit: 24 * time.Hour})
		sl.Cache = lc
		if a.Logged, err = sl.Range(context.Background(), `sum(rate({job="a"}[5m]))`, start, end, 5*time.Minute); err != nil {
			t.Fatal(err)
		}
		if mc.Hits()+lc.Hits() > 0 && mc.Misses()+lc.Misses() > 0 {
			t.Errorf("one replay both read and filled the cache: %d hits, %d misses", mc.Hits()+lc.Hits(), mc.Misses()+lc.Misses())
		}
		return a
	}
	first := replay()
	if len(first.Metrics.ranges) == 0 || len(first.Loki.limits) == 0 {
		t.Fatal("the first replay asked the backends nothing")
	}
	second := replay()
	if len(second.Metrics.ranges) != 0 || len(second.Loki.limits) != 0 {
		t.Errorf("the second replay asked for %d ranges and %d pages of lines, want none", len(second.Metrics.ranges), len(second.Loki.limits))
	}
	first.Metrics, first.Loki, second.Metrics, second.Loki = nil, nil, nil, nil
	if !reflect.DeepEqual(first, second) {
		t.Errorf("the cache's answers differ from the backends':\n%+v\n%+v", second, first)
	}
	if len(first.Sets) == 0 || !first.More || len(first.Lines) != 500 || len(first.Series) != 1 || len(first.Series[0].Points) != 251 {
		t.Errorf("answers: %d sets (more %v), %d lines, %+v", len(first.Sets), first.More, len(first.Lines), first.Series)
	}
}

// TestCacheKeepsOnlySettledAnswers: a range that ends after the cache's settled time is asked for every time and
// never kept, nor is a failed request, and another source's answers aren't served.
func TestCacheKeepsOnlySettledAnswers(t *testing.T) {
	dir := t.TempDir()
	start := time.Unix(1_800_000_000, 0)
	recent, err := query.NewCache(dir, "https://mimir.example.com", start.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	api := &counting{}
	m := query.NewMetrics(api, 1)
	m.Cache = recent
	for range 2 {
		if _, err := m.Range(context.Background(), "x", start, start.Add(2*time.Hour), time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	if len(api.ranges) != 2 || recent.Misses() != 0 || recent.Hits() != 0 {
		t.Errorf("a range ending after the settled time: asked %d times, %d kept, %d read from the cache; want asked twice", len(api.ranges), recent.Misses(), recent.Hits())
	}

	settled := start.Add(48 * time.Hour)
	slowAPI := &slow{limit: 2 * time.Hour}
	c, _ := query.NewCache(dir, "https://loki.example.com", settled)
	l := query.NewLogs(slowAPI)
	l.Cache = c
	if _, err := l.Range(context.Background(), "x", start, start.Add(6*time.Hour), 5*time.Minute); err != nil {
		t.Fatal(err)
	}
	failed := 0
	for _, s := range slowAPI.spans {
		if s > slowAPI.limit {
			failed++
		}
	}
	again := &slow{limit: 2 * time.Hour}
	l = query.NewLogs(again)
	l.Cache, _ = query.NewCache(dir, "https://loki.example.com", settled)
	if _, err := l.Range(context.Background(), "x", start, start.Add(6*time.Hour), 5*time.Minute); err != nil {
		t.Fatal(err)
	}
	if len(again.spans) != failed {
		t.Errorf("the second replay sent %d requests, want only the %d that failed before: %v", len(again.spans), failed, again.spans)
	}

	other := &slow{limit: 24 * time.Hour}
	l = query.NewLogs(other)
	l.Cache, _ = query.NewCache(dir, "https://loki.other.example.com", settled)
	if _, err := l.Range(context.Background(), "x", start, start.Add(6*time.Hour), 5*time.Minute); err != nil {
		t.Fatal(err)
	}
	if len(other.spans) == 0 {
		t.Error("another source was answered from this one's cache")
	}
}

// TestCacheFailureIsNotRetried: a cache that can't keep an answer fails the request with an error naming it, and
// the query layer doesn't take it for an overloaded Loki and ask again smaller.
func TestCacheFailureIsNotRetried(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to read-only directories")
	}
	dir := t.TempDir()
	start := time.Unix(1_800_000_000, 0)
	c, err := query.NewCache(dir, "https://loki.example.com", start.Add(48*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	api := &slow{limit: 24 * time.Hour}
	l := query.NewLogs(api)
	l.Cache = c
	_, err = l.Range(context.Background(), "x", start, start.Add(time.Hour), 5*time.Minute)
	if err == nil || !strings.Contains(err.Error(), "the query cache") {
		t.Fatalf("err = %v, want the cache's failure", err)
	}
	if len(api.spans) != 1 {
		t.Errorf("asked Loki %d times, want once: a full disk isn't a slow Loki", len(api.spans))
	}
	if entries, _ := filepath.Glob(filepath.Join(dir, "*", "*.tmp")); len(entries) > 0 {
		t.Errorf("left temporary files: %v", entries)
	}
}

// labelled adds label listing to a Loki fake.
type labelled struct{ *sized }

func (l *labelled) LabelValues(context.Context, string, string, time.Time, time.Time) ([]string, error) {
	l.limits = append(l.limits, 0)
	return []string{"a", "b"}, nil
}
