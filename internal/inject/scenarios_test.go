package inject_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/alerts"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/inject"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/llm"
	"github.com/Scrin/detective/internal/metricml"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/redact"
	"github.com/Scrin/detective/internal/traces"
)

// The evaluation scenarios, staged in a small synthetic stack: one host running a shop (api, worker), a
// database and journald, with two weeks of ordinary history. Each scenario adds one fault and checks what the
// pipeline makes of it before any LLM: one candidate, with the right signals and the right context attached.

var (
	loc, _ = time.LoadLocation("Europe/Helsinki")
	day    = time.Date(2026, 11, 10, 0, 0, 0, 0, loc)
	start  = day.AddDate(0, 0, -30)
)

type container struct {
	project, name string
	cpu           float64 // usual cores
	lines         float64 // usual log lines a minute
	line          func(m time.Time, i int) string
}

var containers = []container{
	{"shop", "api", 0.6, 4, func(m time.Time, i int) string {
		if m.Minute() == 17 && i == 0 {
			return fmt.Sprintf(`level=error msg="upstream timeout after %dms"`, 3000+m.Hour())
		}
		return fmt.Sprintf(`level=info msg="GET /api/items/%d 200 %dms"`, m.Unix()%997+int64(i), 10+i)
	}},
	{"shop", "worker", 0.3, 2, func(m time.Time, i int) string {
		return fmt.Sprintf(`level=info msg="processed job %d in %dms"`, m.Unix()+int64(i), 50+i)
	}},
	{"db", "postgres", 0.4, 1, func(m time.Time, _ int) string {
		return fmt.Sprintf(`LOG:  checkpoint complete: wrote %d buffers`, m.Unix()%500)
	}},
}

func labels(c container) map[string]string {
	return map[string]string{"host": "web1", "compose_project": c.project, "container_name": c.name}
}

// world builds the ordinary stack. Faults replace its functions.
func world() *inject.World {
	w := &inject.World{Metrics: map[string][]inject.Series{}}
	for _, c := range containers {
		w.Metrics["cpu"] = append(w.Metrics["cpu"], inject.Series{Labels: labels(c), F: func(t time.Time) (float64, bool) {
			return inject.Daily(t, loc, c.cpu, c.cpu/3, c.name), true
		}})
		w.Metrics["start"] = append(w.Metrics["start"], inject.Series{Labels: labels(c), F: func(time.Time) (float64, bool) {
			return float64(start.Unix()), true
		}})
		w.Metrics["reload"] = append(w.Metrics["reload"], inject.Series{Labels: labels(c), F: func(time.Time) (float64, bool) {
			return float64(start.Unix()), true
		}})
		img := labels(c)
		img["image"] = "example/" + c.name + ":1.0"
		w.Metrics["image"] = append(w.Metrics["image"], inject.Series{Labels: img, F: func(time.Time) (float64, bool) { return 1, true }})
		w.Streams = append(w.Streams, inject.Stream{Labels: labels(c), Line: c.line, Rate: func(t time.Time) float64 {
			return inject.Daily(t, loc, c.lines, c.lines/3, c.name+"/logs")
		}})
	}
	w.Metrics["disk"] = []inject.Series{{Labels: map[string]string{"host": "web1", "mountpoint": "/data"}, F: func(t time.Time) (float64, bool) {
		return 0.55 + 0.001*inject.Noise(t, "disk"), true
	}}}
	w.Streams = append(w.Streams, inject.Stream{
		Labels: map[string]string{"host": "web1", "job": "systemd-journal", "unit": "systemd-journald.service"},
		Rate: func(t time.Time) float64 {
			if t.Minute()%10 == 0 {
				return 1
			}
			return 0
		},
		Line: func(m time.Time, _ int) string {
			return fmt.Sprintf("Runtime Journal (/run/log/journal/%x) is %d.0M", m.Unix()%4096, m.Hour())
		},
	})
	return w
}

func signals() []config.Signal {
	return []config.Signal{
		{Name: "cpu", Description: "CPU cores a container uses", PromQL: "cpu", Detectors: []string{"deviation", "shift", "absence"}, Direction: "both", MinDelta: 0.2, Unit: "cores", Require: "workload"},
		{Name: "disk", Description: "share of a filesystem's space in use", PromQL: "disk", Detectors: []string{"saturation"}, Limit: 1, Unit: "ratio", Keep: []string{"mountpoint"}},
		{Name: "start", Description: "container start time", PromQL: "start", Detectors: []string{"restart"}, Restart: "start_time", Require: "workload"},
		{Name: "image", Description: "a container's image", PromQL: "image", Detectors: []string{"version"}, VersionLabel: "image", Require: "workload"},
		{Name: "reload", Description: "a container's configuration", PromQL: "reload", Detectors: []string{"reload"}},
	}
}

func pipeline(t *testing.T, w *inject.World, from, to time.Time) inject.Outcome {
	t.Helper()
	return run(t, w, from, to, nil)
}

// learning runs the pipeline with the learned models on the containers' CPU, at the defaults of `detective run`.
func learning(t *testing.T, w *inject.World, from, to time.Time) inject.Outcome {
	t.Helper()
	return learningAt(t, w, from, to, time.Hour, 15*time.Minute)
}

// learningAt is learning with other times for metricml.open's sustained_for and hold.
func learningAt(t *testing.T, w *inject.World, from, to time.Time, sustainedFor, hold time.Duration) inject.Outcome {
	t.Helper()
	join := metricml.DefaultRollup()
	join.CloseAfter = 30 * time.Minute
	open := metricml.RollupConfig{
		Share: 0.5, MinAnomalous: 3, EscapeAfter: sustainedFor, EscapeRatio: 8, Established: 24 * time.Hour, Hold: hold,
		CloseAfter: 30 * time.Minute,
	}
	return run(t, w, from, to, &inject.MetricML{Metrics: []string{"cpu"}, Join: join, Open: open, Cap: 10, JoinOnly: config.DefaultMetricML().JoinOnly})
}

func run(t *testing.T, w *inject.World, from, to time.Time, ml *inject.MetricML) inject.Outcome {
	t.Helper()
	t.Parallel()
	set := detect.NewSettings(config.DefaultDetect(), loc, time.Minute)
	// A week of baselines and a few hours of log history are plenty for this small world, and keep the race
	// detector's run short.
	set.BaselineDays = 7
	mapping := inventory.NewMapping(config.Entities{Preset: "compose"})
	scopes := []config.Scope{{Name: "web1", Logs: `{host="web1"}`}}
	out, err := inject.Pipeline(context.Background(), w, set, mapping, signals(), scopes, from, to, 6*time.Hour, ml)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// only returns the one candidate that started within [from, to), failing if there isn't exactly one.
func only(t *testing.T, out inject.Outcome, from, to time.Time) correlate.Candidate {
	t.Helper()
	var got []correlate.Candidate
	for _, c := range out.Candidates {
		if !c.Start.Before(from) && c.Start.Before(to) {
			got = append(got, c)
		}
	}
	if len(got) != 1 {
		var titles []string
		for _, c := range out.Candidates {
			titles = append(titles, c.Start.In(loc).Format("01-02 15:04")+" "+c.Title)
		}
		t.Fatalf("want one candidate between %s and %s, got %d; all candidates:\n%s", from.In(loc).Format("01-02 15:04"), to.In(loc).Format("01-02 15:04"), len(got), strings.Join(titles, "\n"))
	}
	return got[0]
}

func has(c correlate.Candidate, detector, name string) bool {
	return slices.ContainsFunc(c.Signals, func(s detect.Signal) bool {
		return s.Detector == detector && (name == "" || strings.HasPrefix(s.Name, name)) && s.Entity.String() != ""
	})
}

func hasChange(c correlate.Candidate, kind string) bool {
	return slices.ContainsFunc(c.Changes, func(ch detect.Change) bool { return ch.Kind == kind })
}

func stream(w *inject.World, name string) *inject.Stream {
	for i := range w.Streams {
		if w.Streams[i].Labels["container_name"] == name || w.Streams[i].Labels["unit"] == name {
			return &w.Streams[i]
		}
	}
	panic("no stream " + name)
}

func series(w *inject.World, metric, name string) *inject.Series {
	for i := range w.Metrics[metric] {
		if w.Metrics[metric][i].Labels["container_name"] == name {
			return &w.Metrics[metric][i]
		}
	}
	panic("no series " + name)
}

func TestQuietDay(t *testing.T) {
	out := pipeline(t, world(), day, day.Add(24*time.Hour))
	if len(out.Candidates) != 0 {
		for _, c := range out.Candidates {
			t.Errorf("%s %s", c.Start.In(loc).Format("15:04"), c.Title)
		}
	}
}

func TestLogFloodDropsOthers(t *testing.T) {
	// The api floods its log; journald rate-limits and the worker's lines get dropped.
	at := day.Add(14 * time.Hour)
	in := func(t time.Time) bool { return !t.Before(at) && t.Before(at.Add(time.Hour)) }
	w := world()
	api, worker, journald := stream(w, "api"), stream(w, "worker"), stream(w, "systemd-journald.service")
	apiRate, apiLine, workerRate, jRate, jLine := api.Rate, api.Line, worker.Rate, journald.Rate, journald.Line
	api.Rate = func(t time.Time) float64 {
		if in(t) {
			return 400
		}
		return apiRate(t)
	}
	api.Line = func(m time.Time, i int) string {
		if in(m) {
			return fmt.Sprintf(`level=info msg="cache refresh for key %d"`, i)
		}
		return apiLine(m, i)
	}
	worker.Rate = func(t time.Time) float64 {
		if in(t) {
			return 0
		}
		return workerRate(t)
	}
	journald.Rate = func(t time.Time) float64 {
		if in(t) && t.Minute()%5 == 0 {
			return 1
		}
		return jRate(t)
	}
	journald.Line = func(m time.Time, i int) string {
		if in(m) {
			return fmt.Sprintf("Suppressed %d messages from docker.service", 9000+m.Minute())
		}
		return jLine(m, i)
	}
	out := pipeline(t, w, day, day.Add(24*time.Hour))
	c := only(t, out, at.Add(-time.Hour), at.Add(2*time.Hour))
	if !has(c, "deviation", "log_volume") || !has(c, "signature", "log_suppression") {
		t.Errorf("the flood and the suppression should be one candidate: %+v", c.Signals)
	}
	if p := c.Primary(); p.Detector != "signature" {
		t.Errorf("primary = %s %s, want the suppression", p.Detector, p.Name)
	}
}

func TestConfigChangeCutsLogVolume(t *testing.T) {
	at := day.Add(11 * time.Hour)
	w := world()
	worker := stream(w, "worker")
	rate := worker.Rate
	worker.Rate = func(t time.Time) float64 {
		if !t.Before(at) {
			return 0
		}
		return rate(t)
	}
	reload := series(w, "reload", "worker")
	reload.F = func(t time.Time) (float64, bool) {
		if !t.Before(at.Add(-10 * time.Minute)) {
			return float64(at.Add(-10 * time.Minute).Unix()), true
		}
		return float64(start.Unix()), true
	}
	out := pipeline(t, w, day, day.Add(24*time.Hour))
	c := only(t, out, at, at.Add(time.Hour))
	if dropped := has(c, "deviation", "log_volume") || has(c, "absence", "log_volume"); !dropped || !hasChange(c, detect.ChangeReload) {
		t.Errorf("want the drop tied to the reload: signals %+v, changes %+v", c.Signals, c.Changes)
	}
}

func TestNightlyJobBecomesRecurring(t *testing.T) {
	// A new nightly job on the worker, from three nights before the test day.
	first := day.AddDate(0, 0, -3)
	w := world()
	worker := stream(w, "worker")
	rate := worker.Rate
	worker.Rate = func(t time.Time) float64 {
		l := t.In(loc)
		if !t.Before(first) && l.Hour() == 3 && l.Minute() < 20 {
			return 200
		}
		return rate(t)
	}
	out := pipeline(t, w, first, day.Add(24*time.Hour))
	last := only(t, out, day.Add(3*time.Hour-10*time.Minute), day.Add(4*time.Hour))
	if len(last.Recurrence) < 2 {
		t.Errorf("by the fourth night it should be recognised as recurring: %d earlier nights, %q", len(last.Recurrence), last.Title)
	}
}

func TestConfigChangeShiftsLevel(t *testing.T) {
	at := day.Add(10 * time.Hour)
	w := world()
	cpu := series(w, "cpu", "api")
	f := cpu.F
	cpu.F = func(t time.Time) (float64, bool) {
		v, ok := f(t)
		if !t.Before(at) {
			v += 1.2
		}
		return v, ok
	}
	img := series(w, "image", "api")
	img.F = func(t time.Time) (float64, bool) { return 1, t.Before(at.Add(-5 * time.Minute)) }
	newImg := map[string]string{"image": "example/api:1.1"}
	for k, v := range labels(containers[0]) {
		newImg[k] = v
	}
	w.Metrics["image"] = append(w.Metrics["image"], inject.Series{Labels: newImg, F: func(t time.Time) (float64, bool) { return 1, !t.Before(at.Add(-5 * time.Minute)) }})
	out := pipeline(t, w, day, day.Add(24*time.Hour))
	c := only(t, out, at, at.Add(time.Hour))
	if changed := has(c, "shift", "cpu") || has(c, "deviation", "cpu"); !changed || !hasChange(c, detect.ChangeVersion) {
		t.Errorf("want the CPU change tied to the new image: signals %+v, changes %+v", c.Signals, c.Changes)
	}
}

// TestLearnedQuietDay: with the learned models on, an ordinary day still makes no candidate: what they find in its
// noise only joins candidates, and nothing meets the conditions to open one.
func TestLearnedQuietDay(t *testing.T) {
	out := learning(t, world(), day, day.Add(24*time.Hour))
	for _, c := range out.Candidates {
		t.Errorf("a candidate on a quiet day: %s %s", c.Start.In(loc).Format("15:04"), c.Title)
	}
}

// TestWorkerOscillates: the worker's CPU starts flipping between 0.15 and 0.45 cores every minute, around its usual
// 0.3: a shape it has never had. The learned models see it at once; its signal joins nothing, and once it has gone
// on for an hour, far beyond every model's bar, it opens a candidate of its own, which says which series and how.
func TestWorkerOscillates(t *testing.T) {
	at := day.Add(10 * time.Hour)
	w := world()
	cpu := series(w, "cpu", "worker")
	f := cpu.F
	cpu.F = func(t time.Time) (float64, bool) {
		v, ok := f(t)
		if !t.Before(at) && t.Before(at.Add(3*time.Hour)) {
			v = 0.15
			if t.Minute()%2 == 0 {
				v = 0.45
			}
		}
		return v, ok
	}
	out := learning(t, w, day, day.Add(24*time.Hour))
	c := only(t, out, at, at.Add(3*time.Hour))
	p := c.Primary()
	if p.Detector != metricml.DetectorName || p.JoinOnly || p.Entity.Workload.Value != "worker" || p.Start.Before(at) || p.Start.After(at.Add(5*time.Minute)) {
		t.Fatalf("primary %+v: want the learned models' signal on the worker, from the oscillation, promoted", p)
	}
	if len(p.Series) != 1 || !p.Series[0].Shape || p.Series[0].Kind != "gauge" {
		t.Fatalf("its series %+v: want the worker's CPU, unusual in shape", p.Series)
	}
	// Its note keeps the series' key, for its page, and its newest hour: the oscillation, as the models saw it.
	if n := p.Series[0]; n.Key == "" || len(n.Values) != 60 || !slices.Contains(n.Values, 0.15) || !slices.Contains(n.Values, 0.45) {
		t.Errorf("its note: key %q, %d values %v; want the key and an hour of the oscillation", n.Key, len(n.Values), n.Values)
	}
}

// TestLearnedShiftAfterRestart: as in TestWorkerOscillates, the worker's CPU starts flipping between 0.15 and 0.45
// cores, but now it begins as the worker restarts, as a new version's would. The learned models see it all the same;
// as it began just after a change on its entity, its signal only joins, and opens no candidate of its own.
func TestLearnedShiftAfterRestart(t *testing.T) {
	learnedShiftAfterRestart(t, day.Add(10*time.Hour), time.Hour, 15*time.Minute)
}

// TestLearnedShiftAfterRestartStrict: the same with open conditions that take longer than correlate.ChangeWindow,
// so the restart must be kept for longer. The pipeline drops old changes every 6 hours: the restart is over two hours
// old when it does at 12:00, and the signal meets the conditions at 12:15.
func TestLearnedShiftAfterRestartStrict(t *testing.T) {
	learnedShiftAfterRestart(t, day.Add(9*time.Hour+45*time.Minute), 2*time.Hour, 30*time.Minute)
}

func learnedShiftAfterRestart(t *testing.T, at time.Time, sustainedFor, hold time.Duration) {
	t.Helper()
	w := world()
	cpu := series(w, "cpu", "worker")
	f := cpu.F
	cpu.F = func(t time.Time) (float64, bool) {
		v, ok := f(t)
		if !t.Before(at) && t.Before(at.Add(3*time.Hour)) {
			v = 0.15
			if t.Minute()%2 == 0 {
				v = 0.45
			}
		}
		return v, ok
	}
	series(w, "start", "worker").F = func(t time.Time) (float64, bool) {
		if t.Before(at) {
			return float64(start.Unix()), true
		}
		return float64(at.Unix()), true
	}
	out := learningAt(t, w, day, day.Add(24*time.Hour), sustainedFor, hold)
	if !slices.ContainsFunc(out.Changes, func(ch detect.Change) bool {
		return ch.Kind == detect.ChangeRestart && ch.Entity.Workload.Value == "worker"
	}) {
		t.Fatalf("no restart recorded for the worker: changes %+v", out.Changes)
	}
	i := slices.IndexFunc(out.Signals, func(s detect.Signal) bool {
		return s.Detector == metricml.DetectorName && s.Entity.Workload.Value == "worker" && !s.Start.Before(at) && s.Start.Before(at.Add(5*time.Minute))
	})
	if i < 0 {
		t.Fatalf("the learned models didn't see the oscillation: signals %+v", out.Signals)
	}
	if s := out.Signals[i]; !s.JoinOnly {
		t.Errorf("the learned models' signal was promoted though it began just after the restart: %+v", s)
	}
	for _, c := range out.Candidates {
		if !c.Start.Before(at.Add(-time.Hour)) && c.Start.Before(at.Add(4*time.Hour)) {
			t.Errorf("a candidate at %s: %s", c.Start.In(loc).Format("15:04"), c.Title)
		}
	}
}

// TestLearnedJoinsDeviation: the api's CPU triples for an hour. The deviation detector opens the candidate; the
// learned models see it too, and their signal joins it as evidence without making it theirs.
func TestLearnedJoinsDeviation(t *testing.T) {
	at := day.Add(14 * time.Hour)
	w := world()
	cpu := series(w, "cpu", "api")
	f := cpu.F
	cpu.F = func(t time.Time) (float64, bool) {
		v, ok := f(t)
		if !t.Before(at) && t.Before(at.Add(time.Hour)) {
			v *= 3
		}
		return v, ok
	}
	out := learning(t, w, day, day.Add(24*time.Hour))
	c := only(t, out, at, at.Add(time.Hour))
	if p := c.Primary(); p.Detector == metricml.DetectorName {
		t.Errorf("the candidate is the learned models': %+v", p)
	}
	if !has(c, "deviation", "cpu") || !has(c, metricml.DetectorName, "cpu") {
		t.Errorf("want the deviation and the learned models' signal on the api's CPU: %+v", c.Signals)
	}
}

// TestTraceErrorJoinsDeviation: the api's CPU triples for an hour, and from the same minute its POST /checkout fails
// with a message it has never shown, while an error it showed three days before goes on. The deviation opens the
// candidate; the new error pattern joins it as evidence; the old one makes nothing.
func TestTraceErrorJoinsDeviation(t *testing.T) {
	at := day.Add(14 * time.Hour)
	w := world()
	cpu := series(w, "cpu", "api")
	f := cpu.F
	cpu.F = func(t time.Time) (float64, bool) {
		v, ok := f(t)
		if !t.Before(at) && t.Before(at.Add(time.Hour)) {
			v *= 3
		}
		return v, ok
	}
	w.TraceErrors = append(w.TraceErrors, inject.TraceError{At: day.Add(-3 * 24 * time.Hour), Service: "api", Name: "GET /health", Message: "context canceled", N: 2})
	for m := range 30 {
		w.TraceErrors = append(w.TraceErrors,
			inject.TraceError{At: at.Add(time.Duration(m) * time.Minute), Service: "api", Name: "POST /checkout", Message: "payment gateway timeout after 30s", N: 4},
			inject.TraceError{At: at.Add(time.Duration(m) * time.Minute), Service: "api", Name: "GET /health", Message: "context canceled", N: 1})
	}
	out := pipeline(t, w, day, day.Add(24*time.Hour))
	c := only(t, out, at, at.Add(time.Hour))
	if p := c.Primary(); p.Detector == traces.DetectorName {
		t.Errorf("the candidate is the trace detector's: %+v", p)
	}
	i := slices.IndexFunc(c.Signals, func(s detect.Signal) bool { return s.Detector == traces.DetectorName })
	if !has(c, "deviation", "cpu") || i < 0 {
		t.Fatalf("want the deviation and the new error pattern in the candidate: %+v", c.Signals)
	}
	if s := c.Signals[i]; !s.JoinOnly || !strings.Contains(s.Summary, `POST /checkout failing with "payment gateway timeout after <NUM>"`) {
		t.Errorf("the trace signal %+v", s)
	}
	var trace []string
	for _, s := range out.Signals {
		if s.Detector == traces.DetectorName {
			trace = append(trace, s.Summary)
		}
	}
	if len(trace) != 1 {
		t.Errorf("trace signals %q: want only the new pattern's", trace)
	}
}

// TestTraceErrorAlone: the worker's job starts failing with a message never seen, and nothing else happens. By default
// its signal only joins, so there's no candidate.
func TestTraceErrorAlone(t *testing.T) {
	at := day.Add(9 * time.Hour)
	w := world()
	for m := range 20 {
		w.TraceErrors = append(w.TraceErrors, inject.TraceError{At: at.Add(time.Duration(m) * time.Minute), Service: "worker", Name: "process batch", Message: "deadlock detected", N: 2})
	}
	out := pipeline(t, w, day, day.Add(24*time.Hour))
	for _, c := range out.Candidates {
		t.Errorf("a candidate at %s: %s", c.Start.In(loc).Format("15:04"), c.Title)
	}
	if !slices.ContainsFunc(out.Signals, func(s detect.Signal) bool { return s.Detector == traces.DetectorName && s.JoinOnly }) {
		t.Errorf("no join-only trace signal: %+v", out.Signals)
	}
}

// lasting is detect.traces.open at its defaults, enabled.
func lasting() config.DetectTracesOpen {
	o := config.DefaultDetect().Traces.Open
	o.Enabled = true
	return o
}

// TestTraceErrorLasts: with detect.traces.open, the worker's new failure, which nothing else shows, opens a candidate as
// it goes on, dated from its beginning, that ends when it does. A minute's burst on the api the same day opens none.
func TestTraceErrorLasts(t *testing.T) {
	at := day.Add(9 * time.Hour)
	w := world()
	w.TracesOpen = lasting()
	for m := range 40 {
		w.TraceErrors = append(w.TraceErrors, inject.TraceError{At: at.Add(time.Duration(m) * time.Minute), Service: "worker", Name: "process batch", Message: "deadlock detected", N: 2})
	}
	w.TraceErrors = append(w.TraceErrors, inject.TraceError{At: at.Add(8 * time.Hour), Service: "api", Name: "GET /orders", Message: "connection reset", N: 400})
	out := pipeline(t, w, day, day.Add(24*time.Hour))
	c := only(t, out, day, day.Add(24*time.Hour))
	p := c.Primary()
	if p.Detector != traces.DetectorName || p.JoinOnly || p.Entity.Workload.Value != "worker" || !p.Start.Equal(at) {
		t.Errorf("the candidate's primary signal %+v: want the worker's error, from %s", p, at)
	}
	if want := at.Add(40 * time.Minute); c.Open() || !p.End.Equal(want) {
		t.Errorf("open %v, its signal ended %s, want %s", c.Open(), p.End, want)
	}
}

// TestTraceErrorsOneOutage: an upstream of the api goes down for an hour and eight of its routes fail, each an error
// it has never shown: one candidate. The worker's own failure that evening opens another, as the outage took one of the
// day's three, not all of them.
func TestTraceErrorsOneOutage(t *testing.T) {
	at, evening := day.Add(9*time.Hour), day.Add(20*time.Hour)
	w := world()
	w.TracesOpen = lasting()
	for m := range 60 {
		for i := range 8 {
			w.TraceErrors = append(w.TraceErrors, inject.TraceError{At: at.Add(time.Duration(m) * time.Minute), Service: "api", Name: "GET /" + string(rune('a'+i)) + "-list", N: 3})
		}
		w.TraceErrors = append(w.TraceErrors, inject.TraceError{At: evening.Add(time.Duration(m) * time.Minute), Service: "worker", Name: "process batch", Message: "deadlock detected", N: 1})
	}
	out := pipeline(t, w, day, day.Add(24*time.Hour))
	outage := only(t, out, at, at.Add(time.Hour))
	if len(outage.Signals) != 8 {
		t.Errorf("%d signals in the outage's candidate, want its 8 routes", len(outage.Signals))
	}
	other := only(t, out, evening, evening.Add(time.Hour))
	if p := other.Primary(); p.Entity.Workload.Value != "worker" {
		t.Errorf("the evening's candidate is about %s", p.Entity)
	}
}

func TestDiskFills(t *testing.T) {
	// From the day before, the disk fills one percentage point an hour: full 45 hours later.
	fill := day.AddDate(0, 0, -1)
	w := world()
	w.Metrics["disk"][0].F = func(t time.Time) (float64, bool) {
		v := 0.55
		if t.After(fill) {
			v += 0.01 * t.Sub(fill).Hours()
		}
		return min(v, 1), true
	}
	full := fill.Add(45 * time.Hour)
	out := pipeline(t, w, fill, full.Add(-2*time.Hour))
	c := only(t, out, fill, full)
	if !has(c, "saturation", "disk") || full.Sub(c.Start) < 18*time.Hour {
		t.Errorf("want a forecast well before full: %s before, %+v", full.Sub(c.Start), c.Signals)
	}
	if !c.Critical {
		t.Error("two hours from full, the forecast should justify critical")
	}
}

// alert is an alert of the stack's own rules, firing from start to end (zero: still firing).
func alert(name string, start, end time.Time, ls ...string) alerts.Alert {
	labels := map[string]string{"alertname": name}
	for i := 0; i+1 < len(ls); i += 2 {
		labels[ls[i]] = ls[i+1]
	}
	return alerts.Alert{Fingerprint: alerts.Fingerprint(labels), Labels: labels, StartsAt: start, EndsAt: end}
}

// TestAlertJoinsDiskFill: the people's own rule fires as the disk nears full: its alert joins Detective's forecast of
// the disk filling, rather than opening a candidate of its own.
func TestAlertJoinsDiskFill(t *testing.T) {
	fill := day.AddDate(0, 0, -1)
	w := world()
	w.Metrics["disk"][0].F = func(t time.Time) (float64, bool) {
		v := 0.55
		if t.After(fill) {
			v += 0.01 * t.Sub(fill).Hours()
		}
		return min(v, 1), true
	}
	full := fill.Add(45 * time.Hour)
	w.Alerts = []alerts.Alert{alert("DiskAlmostFull", fill.Add(40*time.Hour), time.Time{}, "host", "web1", "mountpoint", "/data", "severity", "critical")}
	c := only(t, pipeline(t, w, fill, full.Add(-2*time.Hour)), fill, full)
	if !has(c, "saturation", "disk") || !has(c, alerts.DetectorName, "DiskAlmostFull") {
		t.Errorf("want the forecast and the alert in one candidate: %+v", c.Signals)
	}
}

// TestAlertAlone: an alert on a quiet stack, where Detective saw nothing, opens a candidate of its own.
func TestAlertAlone(t *testing.T) {
	w := world()
	w.Alerts = []alerts.Alert{alert("BackupLate", day.Add(3*time.Hour), day.Add(4*time.Hour), "host", "web1", "job", "backup")}
	c := only(t, pipeline(t, w, day, day.Add(24*time.Hour)), day, day.Add(24*time.Hour))
	if len(c.Signals) != 1 || !has(c, alerts.DetectorName, "BackupLate") {
		t.Errorf("want the alert alone: %+v", c.Signals)
	}
}

// TestAlertStorm: beyond alerts.max_per_day, alerts only join; with nothing open on their entities, they open
// nothing.
func TestAlertStorm(t *testing.T) {
	w := world()
	w.AlertsMaxPerDay = 2
	for i := range 6 {
		host := fmt.Sprintf("edge%d", i)
		w.Alerts = append(w.Alerts, alert("Unreachable", day.Add(2*time.Hour+time.Duration(i)*time.Minute), day.Add(3*time.Hour), "host", host))
	}
	out := pipeline(t, w, day, day.Add(24*time.Hour))
	if len(out.Candidates) != 2 {
		for _, c := range out.Candidates {
			t.Errorf("%s %s", c.Start.In(loc).Format("15:04"), c.Title)
		}
	}
}

func TestVersionBumpThenCrashLoop(t *testing.T) {
	at := day.Add(15 * time.Hour)
	w := world()
	img := series(w, "image", "worker")
	img.F = func(t time.Time) (float64, bool) { return 1, t.Before(at) }
	newImg := map[string]string{"image": "example/worker:2.0"}
	for k, v := range labels(containers[1]) {
		newImg[k] = v
	}
	w.Metrics["image"] = append(w.Metrics["image"], inject.Series{Labels: newImg, F: func(t time.Time) (float64, bool) { return 1, !t.Before(at) }})
	starts := []time.Time{start, at, at.Add(3 * time.Minute), at.Add(7 * time.Minute), at.Add(12 * time.Minute), at.Add(18 * time.Minute)}
	series(w, "start", "worker").F = func(t time.Time) (float64, bool) {
		cur := starts[0]
		for _, s := range starts {
			if !s.After(t) {
				cur = s
			}
		}
		return float64(cur.Unix()), true
	}
	out := pipeline(t, w, day, day.Add(24*time.Hour))
	c := only(t, out, at, at.Add(time.Hour))
	if !has(c, "restart", "start") || !hasChange(c, detect.ChangeVersion) {
		t.Errorf("want the crash loop tied to the version bump: signals %+v, changes %+v", c.Signals, c.Changes)
	}
}

func TestCrashJoinsHarmlessCandidate(t *testing.T) {
	// The worker gets busy at 15:00, which its first triage takes for a busy hour; at 15:40 it starts crash-looping.
	// The crash joins the candidate already judged, and judging it again puts the crash before the model, which
	// makes the candidate notify.
	at := day.Add(15 * time.Hour)
	w := world()
	cpu := series(w, "cpu", "worker")
	usual := cpu.F
	cpu.F = func(t time.Time) (float64, bool) {
		if !t.Before(at) && t.Before(at.Add(2*time.Hour)) {
			return 1.2 + 0.02*inject.Noise(t, "busy"), true
		}
		return usual(t)
	}
	starts := []time.Time{start}
	for _, m := range []time.Duration{40, 44, 49, 55, 62} {
		starts = append(starts, at.Add(m*time.Minute))
	}
	series(w, "start", "worker").F = func(t time.Time) (float64, bool) {
		cur := starts[0]
		for _, s := range starts {
			if !s.After(t) {
				cur = s
			}
		}
		return float64(cur.Unix()), true
	}
	out := pipeline(t, w, day, day.Add(20*time.Hour))
	c := only(t, out, at, at.Add(3*time.Hour))
	i := slices.IndexFunc(c.Signals, func(s detect.Signal) bool { return s.Detector == "restart" && s.Name == "start" })
	if !has(c, "deviation", "cpu") || i < 0 {
		t.Fatalf("want the busy worker and its crash loop in one candidate: %+v", c.Signals)
	}
	crash := c.Signals[i]

	// The first triage, as the live loop makes it at most 15 minutes after the candidate opens: before the crash.
	ctx := context.Background()
	judged := c.Start.Add(15 * time.Minute)
	if !crash.Start.After(judged) {
		t.Fatalf("the crash started at %s, before the first triage at %s", crash.Start.In(loc).Format("15:04"), judged.In(loc).Format("15:04"))
	}
	r, _ := redact.New(nil, nil)
	b := &agent.Builder{Sources: detect.Sources{Metrics: w, Logs: w}, Redact: r, Location: loc}
	model := &crashJudge{}
	tr := agent.NewTriager(model, &config.LLM{Model: "m", Features: config.LLMFeatures{Tools: config.ToolsNative, ResponseFormat: config.ResponseFormatJSONSchema}}, nil, r, "")
	first := asOf(c, judged)
	cs, err := tr.Triage(ctx, first, b.Build(ctx, first, nil, judged), config.SeverityWarning)
	if err != nil {
		t.Fatal(err)
	}
	if f := finding.New(first, cs); f.Notifiable(config.SeverityWarning) {
		t.Fatalf("the first triage notifies: %+v", f.Verdict)
	}

	// Judged again 10 minutes into the crash, with what joined since the first judgement.
	now := crash.Start.Add(10 * time.Minute)
	grown := asOf(c, now)
	var added []string
	for _, s := range grown.Signals {
		if !slices.ContainsFunc(first.Signals, func(f detect.Signal) bool { return f.ID == s.ID }) {
			added = append(added, s.ID)
		}
	}
	pack := b.BuildAgain(ctx, grown, nil, now, agent.Again{Since: judged, Added: added})
	if len(pack.Items) == 0 || pack.Items[0].Kind != "again" || !strings.Contains(pack.Items[0].Text, crash.Summary) {
		t.Fatalf("the evidence must open with what joined, the crash among it: %+v", pack.Items)
	}
	cs, err = tr.Triage(ctx, grown, pack, config.SeverityWarning)
	if err != nil {
		t.Fatal(err)
	}
	if f := finding.New(grown, cs); !f.Notifiable(config.SeverityWarning) {
		t.Errorf("judged again, the crash doesn't notify: %+v, problems %v", f.Verdict, cs.Problems)
	}
}

// asOf is c as it looked at t: the signals that had started, open if they hadn't ended.
func asOf(c correlate.Candidate, t time.Time) correlate.Candidate {
	out := c
	out.Signals = nil
	for _, s := range c.Signals {
		if s.Start.After(t) {
			continue
		}
		if s.End.After(t) {
			s.End = time.Time{}
		}
		out.Signals = append(out.Signals, s)
	}
	return out
}

// crashJudge stands in for the model: a busy worker is expected, but restarts that joined after a judgement are an
// anomaly, citing the item that says so.
type crashJudge struct{}

func (crashJudge) Chat(_ context.Context, req llm.Request) (*llm.Response, error) {
	evidence := req.Messages[1].Content
	v := map[string]any{
		"verdict": "expected", "severity": "info", "confidence": "high", "title": "The worker's busy hour",
		"summary": "The worker is busier than usual.", "causes": []any{}, "next_checks": []string{},
	}
	if strings.Contains(evidence, "E1 [again]") && strings.Contains(evidence, "restarted") {
		v = map[string]any{
			"verdict": "anomaly", "severity": "warning", "confidence": "high", "title": "The worker is crash-looping",
			"summary": "The worker began restarting after the earlier judgement.", "next_checks": []string{"Read the worker's log before each restart."},
			"causes": []any{map[string]any{"text": "The worker keeps restarting since the earlier judgement", "evidence": []string{"E1"}, "quotes": []string{"restarted"}}},
		}
	}
	content, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return &llm.Response{Choices: []llm.Choice{{Message: llm.Message{Role: "assistant", Content: string(content)}, FinishReason: "stop"}}}, nil
}

func TestNewErrorAtLowVolume(t *testing.T) {
	at := day.Add(20 * time.Hour)
	w := world()
	pg := stream(w, "postgres")
	rate, line := pg.Rate, pg.Line
	pg.Rate = func(t time.Time) float64 {
		if !t.Before(at) && t.Before(at.Add(3*time.Minute)) {
			return 1
		}
		return rate(t)
	}
	pg.Line = func(m time.Time, i int) string {
		if !m.Before(at) && m.Before(at.Add(3*time.Minute)) {
			return fmt.Sprintf(`ERROR:  could not read block %d in file "base/16384/2619": read only 0 of 8192 bytes`, 100+m.Minute())
		}
		return line(m, i)
	}
	out := pipeline(t, w, day, day.Add(24*time.Hour))
	c := only(t, out, at, at.Add(time.Hour))
	if !has(c, "template", "new/") {
		t.Errorf("three lines of a new error should make a candidate: %+v", c.Signals)
	}
}

// counting counts the samples of history and the log lines a world is asked for.
type counting struct {
	*inject.World
	step           time.Duration
	samples, lines atomic.Int64
}

func (c *counting) Range(ctx context.Context, q string, start, end time.Time, step time.Duration) ([]query.Series, error) {
	if step == c.step {
		c.samples.Add(int64(end.Sub(start)/step) + 1)
	}
	return c.World.Range(ctx, q, start, end, step)
}

func (c *counting) Lines(ctx context.Context, q string, start, end time.Time, limit int) ([]query.LogLine, bool, error) {
	ls, more, err := c.World.Lines(ctx, q, start, end, limit)
	c.lines.Add(int64(len(ls)))
	return ls, more, err
}

// TestRestartFromSnapshots restarts Detective at noon from snapshots of its history and log rates, and again without
// them; an hour later the api's CPU series goes missing for an hour. Both find the same signals and changes from the
// restart on, but the restart from snapshots reads a sliver of the history, and none of the day of log lines.
func TestRestartFromSnapshots(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	w := world()
	set := detect.NewSettings(config.DefaultDetect(), loc, time.Minute)
	set.BaselineDays = 7
	mapping := inventory.NewMapping(config.Entities{Preset: "compose"})
	scopes := []config.Scope{{Name: "web1", Logs: `{host="web1"}`}}
	sigs := append(signals(), detect.ScopeSignals(scopes)...)
	crash := day.Add(13 * time.Hour)
	api := series(w, "cpu", "api")
	cpu := api.F
	api.F = func(t time.Time) (float64, bool) {
		if !t.Before(crash) && t.Before(crash.Add(time.Hour)) {
			return 0, false
		}
		return cpu(t)
	}

	type run struct {
		src    *counting
		engine *detect.Engine
		intake *detect.Intake
	}
	start := func() run {
		src := &counting{World: w, step: set.HistoryStep}
		return run{src, detect.New(set, detect.Sources{Metrics: src, Logs: src}, mapping, sigs, nil), detect.NewIntake(set, src, scopes, mapping)}
	}
	evaluate := func(r run, from, to time.Time) (out detect.Result) {
		for cur := from; cur.Before(to); cur = cur.Add(time.Minute) {
			res := r.engine.Evaluate(ctx, cur, cur.Add(time.Minute))
			lr := r.intake.Evaluate(ctx, cur, cur.Add(time.Minute))
			for _, err := range append(res.Errors, lr.Errors...) {
				t.Fatal(err)
			}
			out.Opened = append(append(out.Opened, res.Opened...), lr.Opened...)
			out.Closed = append(append(out.Closed, res.Closed...), lr.Closed...)
			out.Changes = append(out.Changes, res.Changes...)
		}
		return out
	}

	before := start()
	if err := before.intake.Seed(ctx, day.Add(6*time.Hour), day.Add(9*time.Hour)); err != nil {
		t.Fatal(err)
	}
	restart := day.Add(12 * time.Hour)
	evaluate(before, day.Add(9*time.Hour), restart)
	baselines, err := before.engine.Snapshots()
	if err != nil {
		t.Fatal(err)
	}
	rates, err := before.intake.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	templates, known := before.intake.State()

	warm, cold := start(), start()
	if r := warm.engine.Restore(ctx, baselines, restart); len(r.Cold) != 0 {
		t.Fatalf("baselines not restored: %v", r.Cold)
	}
	for _, r := range []run{warm, cold} {
		r.intake.Restore(templates, known)
	}
	readTo, _, why := warm.intake.RestoreSnapshot(rates)
	if why != "" {
		t.Fatal(why)
	}
	if err := warm.intake.Seed(ctx, readTo, restart); err != nil {
		t.Fatal(err)
	}
	if err := cold.intake.Seed(ctx, restart.Add(-24*time.Hour), restart); err != nil {
		t.Fatal(err)
	}
	got, want := evaluate(warm, restart, day.Add(16*time.Hour)), evaluate(cold, restart, day.Add(16*time.Hour))
	if !slices.ContainsFunc(want.Opened, func(s detect.Signal) bool { return s.Name == "cpu" }) {
		t.Fatalf("no signal for the crash after a cold restart: %+v", want.Opened)
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("after a restart from snapshots:\n%+v\nwithout:\n%+v", got, want)
	}
	t.Logf("samples of history: %d from snapshots, %d without; log lines: %d, %d", warm.src.samples.Load(), cold.src.samples.Load(),
		warm.src.lines.Load(), cold.src.lines.Load())
	if warm.src.samples.Load()*20 > cold.src.samples.Load() || warm.src.lines.Load()*2 > cold.src.lines.Load() {
		t.Error("the restart from snapshots read about as much as the one without")
	}
}
