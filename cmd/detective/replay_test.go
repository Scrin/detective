package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/common/model"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/query"
)

// ownMetrics answers only the query for Detective's start, when it has one, and counts the queries.
type ownMetrics struct {
	started time.Time
	queries int
}

func (o *ownMetrics) Range(_ context.Context, q string, _, end time.Time, _ time.Duration) ([]query.Series, error) {
	o.queries++
	if o.started.IsZero() || !strings.Contains(q, "process_start_time_seconds") {
		return nil, nil
	}
	return []query.Series{{Points: []query.Point{{T: end, V: float64(o.started.Unix())}}}}, nil
}

// TestReplaySelf checks that a replay rebuilds Detective's own load once per time it replays, and does without it,
// warning once, when the metrics store has none.
func TestReplaySelf(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 11, 10, 10, 5, 0, 0, time.UTC)
	own := &ownMetrics{started: at.Add(-10 * time.Minute)}
	self := &selfLoads{from: own, views: map[int64]agent.SelfLoad{}}
	s := self.at(ctx, at)
	if s == nil || !s.View(at.Add(-time.Hour), at).Started.Equal(own.started) {
		t.Fatalf("self load %+v, want one that started at %s", s, own.started)
	}
	n := own.queries
	if self.at(ctx, at) == nil || own.queries != n {
		t.Errorf("replaying the same time again queried %d more times, want it remembered", own.queries-n)
	}

	none := &selfLoads{from: &ownMetrics{}, views: map[int64]agent.SelfLoad{}}
	if s := none.at(ctx, at); s != nil || !none.warned {
		t.Errorf("without Detective's metrics: self load %+v, warned %v", s, none.warned)
	}
	if s := none.at(ctx, at.Add(time.Hour)); s != nil {
		t.Errorf("a self load later without metrics: %+v", s)
	}
	if (&selfLoads{}).at(ctx, at) != nil {
		t.Error("a self load without a metrics store")
	}
}

// queriedAt keeps the end of each query's range, by the query.
type queriedAt struct {
	mu   sync.Mutex
	ends map[string]time.Time
}

func (q *queriedAt) Range(_ context.Context, promql string, _, end time.Time, _ time.Duration) ([]query.Series, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.ends[promql] = end
	return nil, nil
}

// TestReplayersAtOnce checks that replays made at once each see their own time: the tools of each case's triage read
// up to that case's time, not another's.
func TestReplayersAtOnce(t *testing.T) {
	const n = 8
	caseName := regexp.MustCompile(`case\d+`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		time.Sleep(20 * time.Millisecond) // so all of them have set their time before the first tool runs
		msg := map[string]any{"role": "assistant"}
		if req.Messages[len(req.Messages)-1].Role == "user" {
			msg["tool_calls"] = []map[string]any{{"id": "1", "type": "function", "function": map[string]any{
				"name": "query_metrics", "arguments": fmt.Sprintf(`{"query":%q,"hours":1}`, caseName.FindString(req.Messages[1].Content)),
			}}}
		} else {
			msg["content"] = `{"verdict":"expected","severity":"info","confidence":"high","title":"judged","summary":"Judged.","causes":[],"next_checks":[]}`
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{"message": msg}}})
	}))
	defer srv.Close()
	cfg := &config.Config{Location: time.UTC, LLM: &config.LLM{
		BaseURL: srv.URL + "/v1", Model: "m", Timeout: model.Duration(10 * time.Second), MaxToolRounds: 2,
		Features: config.LLMFeatures{Tools: config.ToolsNative, ResponseFormat: "json_schema"},
	}}
	read := &queriedAt{ends: map[string]time.Time{}}
	rps, err := newReplayers(cfg, cfg.LLM, &conn.Endpoints{}, detect.Sources{Metrics: read}, nil, nil, n)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 11, 10, 10, 0, 0, 0, time.UTC)
	at := func(i int) time.Time { return t0.Add(time.Duration(i) * 24 * time.Hour) }
	var wg sync.WaitGroup
	for i, rp := range rps {
		wg.Go(func() {
			c := correlate.Candidate{ID: fmt.Sprint("c", i), Start: at(i), Signals: []detect.Signal{{ID: "s", Start: at(i), Summary: fmt.Sprintf("case%d is odd", i)}}}
			if r := rp.triageAt(t.Context(), c, nil, at(i), nil); r.Error != "" {
				t.Errorf("case %d: %s", i, r.Error)
			}
		})
	}
	wg.Wait()
	for i := range n {
		if got := read.ends[fmt.Sprint("case", i)]; !got.Equal(at(i)) {
			t.Errorf("case %d's tool read up to %s, want its own time, %s", i, got, at(i))
		}
	}
}

// TestReplayTriage checks that a backtest's triage judges as many candidates at once as it's told, never more, and
// returns them in order, each judged as of its own time.
func TestReplayTriage(t *testing.T) {
	const n, parallel = 9, 3
	caseName := regexp.MustCompile(`case\d+`)
	var (
		mu             sync.Mutex
		asking, most   int
		together, once = make(chan struct{}), sync.Once{}
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		asking++
		if most = max(most, asking); asking == parallel {
			once.Do(func() { close(together) })
		}
		mu.Unlock()
		select {
		case <-together: // the first ones wait for each other, so they're surely at once
		case <-time.After(5 * time.Second):
		}
		time.Sleep(20 * time.Millisecond) // and one too many would come while they're here
		mu.Lock()
		asking--
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{"message": map[string]any{
			"role":    "assistant",
			"content": fmt.Sprintf(`{"verdict":"expected","severity":"info","confidence":"high","title":%q,"summary":"Judged.","causes":[],"next_checks":[]}`, caseName.FindString(req.Messages[1].Content)),
		}}}})
	}))
	defer srv.Close()
	cfg := &config.Config{Location: time.UTC, LLM: &config.LLM{
		BaseURL: srv.URL + "/v1", Model: "m", Timeout: model.Duration(10 * time.Second),
		MaxToolRounds: 2, Features: config.LLMFeatures{Tools: config.ToolsNative, ResponseFormat: "json_schema"},
	}}
	t0 := time.Date(2026, 11, 10, 10, 0, 0, 0, time.UTC)
	var cands []correlate.Candidate
	for i := range n {
		at := t0.Add(time.Duration(i) * 24 * time.Hour)
		cands = append(cands, correlate.Candidate{ID: fmt.Sprint("c", i), Start: at, Signals: []detect.Signal{{ID: "s", Start: at, Summary: fmt.Sprintf("case%d is odd", i)}}})
	}
	var progress bytes.Buffer
	src := detect.Sources{Metrics: &queriedAt{ends: map[string]time.Time{}}}
	out, err := replayTriage(t.Context(), cfg, &conn.Endpoints{}, src, nil, nil, cands, n, parallel, &progress, nil)
	if err != nil {
		t.Fatal(err)
	}
	if most != parallel {
		t.Errorf("%d judged at once, want %d", most, parallel)
	}
	if len(out) != n {
		t.Fatalf("%d judged, want %d", len(out), n)
	}
	for i, r := range out {
		if r.Error != "" || r.Finding == nil || r.Finding.Verdict.Title != fmt.Sprint("case", i) {
			t.Errorf("answer %d is %+v (%s), want case%d's", i, r.Finding, r.Error, i)
		}
		if want := cands[i].Start.Add(replaySettle); r.Candidate != cands[i].ID || !r.At.Equal(want) {
			t.Errorf("answer %d is %s's as of %s, want %s's as of %s", i, r.Candidate, r.At, cands[i].ID, want)
		}
	}
	if p := progress.String(); strings.Count(p, "\n") != n || !strings.Contains(p, "triaged 9 of 9") {
		t.Errorf("progress:\n%s", p)
	}
}

// TestReplayersBoots checks that a replay's evidence can say which hosts booted together, as the live loop's can.
func TestReplayersBoots(t *testing.T) {
	cfg := &config.Config{Location: time.UTC, LLM: &config.LLM{BaseURL: "http://llm.example.com/v1", Model: "m"}}
	src := detect.Sources{Metrics: &queriedAt{ends: map[string]time.Time{}}}
	engine := detect.New(detect.Settings{Interval: time.Minute}, src, inventory.NewMapping(config.Entities{Preset: "compose"}), detect.Catalogue(), nil)
	rps, err := newReplayers(cfg, cfg.LLM, &conn.Endpoints{}, src, nil, engine, 1)
	if err != nil {
		t.Fatal(err)
	}
	if b := rps[0].builder; b.Split == nil || b.Boots == nil || len(b.Boots()) == 0 {
		t.Error("the replay's evidence builder lacks the engine's queries")
	}
}
