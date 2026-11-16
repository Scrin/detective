package logging_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/logging"
)

// lines decodes the JSON lines written so far.
func lines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if l == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("%q: %v", l, err)
		}
		out = append(out, m)
	}
	buf.Reset()
	return out
}

func TestLevels(t *testing.T) {
	for i, name := range logging.Names {
		l, err := logging.ParseLevel(strings.ToUpper(name))
		if err != nil || logging.Name(l) != strings.ToUpper(name) {
			t.Errorf("%s: %v, %v", name, l, err)
		}
		if i > 0 {
			prev, _ := logging.ParseLevel(logging.Names[i-1])
			if prev >= l {
				t.Errorf("%s isn't above %s", name, logging.Names[i-1])
			}
		}
	}
	if _, err := logging.ParseLevel("verbose"); err == nil || !strings.Contains(err.Error(), "notice") {
		t.Errorf("an unknown level: %v, want an error that lists the levels", err)
	}
	if _, err := logging.ParseLevels("info", map[string]string{"llm": "debug", "nope": "info"}); err == nil || !strings.Contains(err.Error(), `"nope"`) {
		t.Errorf("an unknown component: %v", err)
	}
}

// TestComponents checks that a component's own level overrides the general one, both ways, and that lines read as
// people and LogQL want them: named levels, durations as strings, times in UTC.
func TestComponents(t *testing.T) {
	var buf bytes.Buffer
	levels, err := logging.ParseLevels("notice", map[string]string{"llm": "debug", "query": "error"})
	if err != nil {
		t.Fatal(err)
	}
	log, _, err := logging.New(logging.Options{Writer: &buf, Levels: levels})
	if err != nil {
		t.Fatal(err)
	}
	llm, query, runner := log.With("component", "llm"), log.With("component", "query"), log.With("component", "runner")
	llm.Debug("llm request", "duration", 1500*time.Millisecond)
	llm.Log(t.Context(), logging.LevelTrace, "llm exchange")
	query.Warn("query slow")
	query.Error("query failed")
	runner.Info("candidate opened")
	runner.Log(t.Context(), logging.LevelNotice, "starting")
	runner.Log(t.Context(), logging.LevelCritical, "can't start")

	got := lines(t, &buf)
	var msgs []string
	for _, l := range got {
		msgs = append(msgs, l["level"].(string)+" "+l["msg"].(string))
	}
	want := []string{"DEBUG llm request", "ERROR query failed", "NOTICE starting", "CRITICAL can't start"}
	if strings.Join(msgs, "|") != strings.Join(want, "|") {
		t.Errorf("lines = %v, want %v", msgs, want)
	}
	if got[0]["duration"] != "1.5s" || !strings.HasSuffix(got[0]["time"].(string), "Z") {
		t.Errorf("first line = %v, want the duration as 1.5s and the time in UTC", got[0])
	}
}

// TestCountLines checks that every line written is counted by its level and component, and only lines written.
func TestCountLines(t *testing.T) {
	var buf bytes.Buffer
	levels, err := logging.ParseLevels("info", map[string]string{"llm": "debug"})
	if err != nil {
		t.Fatal(err)
	}
	log, ctl, err := logging.New(logging.Options{Writer: &buf, Levels: levels})
	if err != nil {
		t.Fatal(err)
	}
	counted := map[string]int{}
	ctl.CountLines(func(level, component string) { counted[level+" "+component]++ })
	llm, query := log.With("component", "llm"), log.With("component", "query")
	llm.Debug("llm request")
	query.Debug("query") // below query's level: not written, not counted
	query.Warn("query slow")
	query.Warn("query slow")
	log.Error("no component")
	want := map[string]int{"DEBUG llm": 1, "WARN query": 2, "ERROR ": 1}
	if len(counted) != len(want) {
		t.Errorf("counted %v, want %v", counted, want)
	}
	for k, n := range want {
		if counted[k] != n {
			t.Errorf("counted %v, want %v", counted, want)
		}
	}
}

// TestRuntimeChange changes the levels for an hour and checks that they revert by themselves, with a NOTICE for
// each change.
func TestRuntimeChange(t *testing.T) {
	var buf bytes.Buffer
	clk := clock.NewManual(time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC))
	log, ctl, err := logging.New(logging.Options{Writer: &buf, Levels: logging.Levels{Level: logging.LevelInfo}, Clock: clk})
	if err != nil {
		t.Fatal(err)
	}
	detect := log.With("component", "detect")
	debug, _ := logging.ParseLevels("info", map[string]string{"detect": "debug"})
	if err := ctl.Set(debug, 0, "API"); err == nil {
		t.Error("a change of no length was accepted")
	}
	if err := ctl.Set(debug, 25*time.Hour, "API"); err == nil {
		t.Error("a change longer than a day was accepted")
	}
	if err := ctl.Set(debug, time.Hour, "web UI"); err != nil {
		t.Fatal(err)
	}
	detect.Debug("signal held back")
	if st := ctl.State(); st.Effective.For("detect") != logging.LevelDebug || !st.Until.Equal(clk.Now().Add(time.Hour)) {
		t.Errorf("state = %+v", st)
	}
	clk.Advance(time.Hour)
	detect.Debug("signal held back")
	detect.Info("signal opened")

	var msgs []string
	for _, l := range lines(t, &buf) {
		msgs = append(msgs, l["level"].(string)+" "+l["msg"].(string))
		if l["msg"] == "log levels changed" && (l["via"] != "web UI" || l["for"] != "1h0m0s" || l["to_components"].(map[string]any)["detect"] != "debug") {
			t.Errorf("change = %v", l)
		}
	}
	want := []string{"NOTICE log levels changed", "DEBUG signal held back", "NOTICE log levels reverted", "INFO signal opened"}
	if strings.Join(msgs, "|") != strings.Join(want, "|") {
		t.Errorf("lines = %v, want %v", msgs, want)
	}
	if st := ctl.State(); st.Effective.For("detect") != logging.LevelInfo || !st.Until.IsZero() {
		t.Errorf("after the revert: %+v", st)
	}

	if err := ctl.Set(debug, time.Hour, "API"); err != nil {
		t.Fatal(err)
	}
	ctl.Reset("API")
	if st := ctl.State(); st.Effective.For("detect") != logging.LevelInfo {
		t.Errorf("after a reset: %+v", st)
	}
	if got := lines(t, &buf); len(got) != 2 || got[1]["msg"] != "log levels reset" {
		t.Errorf("reset lines = %v", got)
	}
}

// TestTraceIDs puts the trace and span a line was logged in on it, when that trace is sampled, so the line leads to
// its trace.
func TestTraceIDs(t *testing.T) {
	var buf bytes.Buffer
	log, _, err := logging.New(logging.Options{Writer: &buf, Levels: logging.Levels{Level: logging.LevelInfo}})
	if err != nil {
		t.Fatal(err)
	}
	tid, _ := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
	sid, _ := trace.SpanIDFromHex("00f067aa0ba902b7")
	sampled := trace.ContextWithSpanContext(t.Context(), trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled}))
	unsampled := trace.ContextWithSpanContext(t.Context(), trace.NewSpanContext(trace.SpanContextConfig{TraceID: tid, SpanID: sid}))
	log.InfoContext(sampled, "traced")
	log.InfoContext(unsampled, "not sampled")
	log.Info("no context")
	got := lines(t, &buf)
	if got[0]["trace_id"] != "4bf92f3577b34da6a3ce929d0e0e4736" || got[0]["span_id"] != "00f067aa0ba902b7" {
		t.Errorf("traced line = %v", got[0])
	}
	for _, l := range got[1:] {
		if _, ok := l["trace_id"]; ok {
			t.Errorf("a line outside a sampled trace has a trace_id: %v", l)
		}
	}
}
