package main

import (
	"net/url"
	"strings"
	"testing"

	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/query"
)

// TestReplayFlags: history replays are paced by default and refuse a share outside (0, 1]; -cache gives each backend
// a cache of its own in the directory; the summary says nothing until the pacing or the cache did something.
func TestReplayFlags(t *testing.T) {
	fs := newFlagSet("test")
	rf := addReplayFlags(fs, true)
	if err := fs.Parse(nil); err != nil {
		t.Fatal(err)
	}
	if err := rf.check(); err != nil || *rf.pace != query.DefaultShare {
		t.Errorf("by default: pace %g, %v; want %g", *rf.pace, err, query.DefaultShare)
	}
	for _, bad := range []string{"0", "-1", "1.5"} {
		fs := newFlagSet("test")
		rf := addReplayFlags(fs, false)
		if err := fs.Parse([]string{"-pace", bad}); err != nil {
			t.Fatal(err)
		}
		if err := rf.check(); err == nil || !strings.Contains(err.Error(), "-pace") {
			t.Errorf("-pace %s: %v, want refused", bad, err)
		}
		if rf.cache != nil {
			t.Error("-cache without asking for it")
		}
	}

	dir := t.TempDir()
	fs = newFlagSet("test")
	rf = addReplayFlags(fs, true)
	if err := fs.Parse([]string{"-pace", "0.25", "-cache", dir}); err != nil {
		t.Fatal(err)
	}
	mimir, _ := url.Parse("https://mimir.example.com/prometheus")
	lokiURL, _ := url.Parse("https://loki.example.com")
	eps := &conn.Endpoints{Prometheus: &conn.Endpoint{Base: mimir}, Loki: &conn.Endpoint{Base: lokiURL}}
	m, l := query.NewMetrics(nil, 1), query.NewLogs(nil)
	if err := rf.apply(eps, m, l, nil); err != nil {
		t.Fatal(err)
	}
	if m.Pace == nil || m.Pace.Share != 0.25 || l.Pace == nil || l.Pace.Share != 0.25 {
		t.Errorf("paces: %+v, %+v; want a quarter each", m.Pace, l.Pace)
	}
	if m.Cache == nil || l.Cache == nil || m.Cache == l.Cache {
		t.Errorf("caches: %p, %p; want one each", m.Cache, l.Cache)
	}
	load := &queryLoad{}
	if line := paceSummary(load, m, l, nil); line != "" || len(load.Backends) != 0 {
		t.Errorf("before any request: %q, %+v; want nothing", line, load.Backends)
	}
}
