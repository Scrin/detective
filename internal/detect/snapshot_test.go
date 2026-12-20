package detect_test

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/query"
)

// counted is a source that counts the samples of history it's asked for: those at the history step.
type counted struct {
	synth
	mu      sync.Mutex
	samples int
}

func (c *counted) Range(ctx context.Context, q string, start, end time.Time, step time.Duration) ([]query.Series, error) {
	if step == settings().HistoryStep {
		c.mu.Lock()
		c.samples += int(end.Sub(start)/step) + 1
		c.mu.Unlock()
	}
	return c.synth.Range(ctx, q, start, end, step)
}

// restartWorld is a load that spikes at 14:00, and a component whose version changes at 08:00 and again at 18:00.
func restartWorld() (synth, []config.Signal) {
	spikeAt, bump, bump2 := day.Add(14*time.Hour), day.Add(8*time.Hour), day.Add(18*time.Hour)
	version := func(v string) map[string]string {
		return map[string]string{"host": "a", "job": "loki", "component": "loki", "version": v}
	}
	src := synth{
		"load": {{labels: hostA, f: func(t time.Time) (float64, bool) {
			v := daily(t, helsinki)
			if !t.Before(spikeAt) && t.Before(spikeAt.Add(30*time.Minute)) {
				v *= 3
			}
			return v, true
		}}},
		"build": {
			{labels: version("3.5.0"), f: func(t time.Time) (float64, bool) { return 1, t.Before(bump.Add(time.Minute)) }},
			{labels: version("3.6.1"), f: func(t time.Time) (float64, bool) { return 1, !t.Before(bump) && t.Before(bump2.Add(time.Minute)) }},
			{labels: version("3.7.0"), f: func(t time.Time) (float64, bool) { return 1, !t.Before(bump2) }},
		},
	}
	build := signal("build", config.DetectorVersion)
	build.VersionLabel = "version"
	build.Keep = []string{"component"}
	return src, []config.Signal{signal("load", config.DetectorDeviation), build}
}

func engine(src detect.Source, signals []config.Signal) *detect.Engine {
	return detect.New(settings(), detect.Sources{Metrics: src}, inventory.NewMapping(config.Entities{Preset: "compose"}), signals, nil)
}

// evaluateLive runs e from `from` to `to` a minute at a time, as the live loop does, and returns what it found.
func evaluateLive(t *testing.T, e *detect.Engine, from, to time.Time) detect.Result {
	t.Helper()
	var all detect.Result
	for cur := from; cur.Before(to); cur = cur.Add(time.Minute) {
		r := e.Evaluate(context.Background(), cur, cur.Add(time.Minute))
		for _, err := range r.Errors {
			t.Fatal(err)
		}
		all.Opened = append(all.Opened, r.Opened...)
		all.Closed = append(all.Closed, r.Closed...)
		all.Changes = append(all.Changes, r.Changes...)
	}
	return all
}

// TestRestartFromSnapshot restarts at noon, after Detective ran from 06:00, from a snapshot of its history, and
// compares the afternoon with a restart that reads the history whole: the same signals and changes, from a fraction
// of the samples.
func TestRestartFromSnapshot(t *testing.T) {
	src, signals := restartWorld()
	before := engine(src, signals)
	evaluateLive(t, before, day.Add(6*time.Hour), day.Add(12*time.Hour))
	snaps, err := before.Snapshots()
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 2 {
		t.Fatalf("snapshots %v, want one a signal", snaps)
	}

	restart := day.Add(12*time.Hour + 5*time.Minute)
	warmSrc, coldSrc := &counted{synth: src}, &counted{synth: src}
	warm, cold := engine(warmSrc, signals), engine(coldSrc, signals)
	if r := warm.Restore(context.Background(), snaps, restart); len(r.Signals) != 2 || len(r.Cold) != 0 {
		t.Fatalf("restored %+v", r)
	}
	if r := cold.Restore(context.Background(), nil, restart); len(r.Cold) != 2 || r.Cold["load"] != "no saved history" {
		t.Fatalf("restored with nothing saved %+v", r)
	}
	got, want := evaluateLive(t, warm, restart, day.Add(20*time.Hour)), evaluateLive(t, cold, restart, day.Add(20*time.Hour))
	if len(want.Opened) != 1 || len(want.Changes) != 1 {
		t.Fatalf("a cold restart found %+v; the test needs the spike and the 18:00 version change", want)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("after a restart from a snapshot:\n%+v\nafter one that read the history whole:\n%+v", got, want)
	}
	if warmSrc.samples*20 > coldSrc.samples {
		t.Errorf("the restart from a snapshot asked for %d samples of history, the one without %d", warmSrc.samples, coldSrc.samples)
	}
	t.Logf("samples of history: %d from a snapshot, %d without", warmSrc.samples, coldSrc.samples)
}

// TestSnapshotFallbacks reads the history whole when the snapshot is from other settings, older than the baseline
// window, or unreadable, and keeps it when only a threshold changed.
func TestSnapshotFallbacks(t *testing.T) {
	src, signals := restartWorld()
	before := engine(src, signals)
	evaluateLive(t, before, day.Add(6*time.Hour), day.Add(7*time.Hour))
	snaps, err := before.Snapshots()
	if err != nil {
		t.Fatal(err)
	}
	restart := day.Add(7 * time.Hour)
	changed := func(f func(*config.Signal)) []config.Signal {
		out := append([]config.Signal(nil), signals...)
		f(&out[0])
		return out
	}
	broken := append([]detect.Snapshot(nil), snaps...)
	broken[0].Data = []byte("not a snapshot")
	for _, tc := range []struct {
		name    string
		signals []config.Signal
		snaps   []detect.Snapshot
		at      time.Time
		want    string
	}{
		{"threshold", changed(func(s *config.Signal) { s.MinDelta = 5 }), snaps, restart, ""},
		{"query", changed(func(s *config.Signal) { s.PromQL = "load * 2" }), snaps, restart, "the signal's query or the history settings changed"},
		{"too old", signals, snaps, restart.Add(8 * 24 * time.Hour), "the saved history is older than the baseline window"},
		{"unreadable", signals, broken, restart, "the saved history can't be read: gzip: invalid header"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := engine(src, tc.signals).Restore(context.Background(), tc.snaps, tc.at)
			if got := r.Cold["load"]; got != tc.want {
				t.Errorf("load: %q, want %q", got, tc.want)
			}
		})
	}

	// Another source's label lists, such as a new source's defaults, leave a metric signal's history as it is; its own
	// source's lists don't.
	for _, tc := range []struct {
		source, want string
	}{
		{inventory.SourceAlerts, ""},
		{inventory.SourceMetrics, "the signal's query or the history settings changed"},
	} {
		mapping := inventory.NewMapping(config.Entities{Preset: "compose", Sources: map[string]config.Levels{tc.source: {Scope: []string{"instance"}}}})
		r := detect.New(settings(), detect.Sources{Metrics: src}, mapping, signals, nil).Restore(context.Background(), snaps, restart)
		if got := r.Cold["load"]; got != tc.want {
			t.Errorf("with %s's lists changed: %q, want %q", tc.source, got, tc.want)
		}
	}
}

// TestIntakeRestartFromSnapshot restarts the log intake at 08:00. A usual daily burst of an error comes at 09:00,
// and a far bigger one at 15:00. Restarted from a snapshot of its rates, the intake knows the week of bursts, and
// only the big one counts; restarted by reading the last day, it knows only yesterday's smaller burst, and the usual
// one at 09:00 looks far above its rate too.
func TestIntakeRestartFromSnapshot(t *testing.T) {
	burst := func(at time.Time, n int) (out lines) {
		for i := range n {
			out = append(out, query.LogLine{T: at.Add(time.Duration(i) * 10 * time.Second), Labels: appLabels, Line: fmt.Sprintf("dial tcp 192.0.2.%d: connection refused", i%250)})
		}
		return out
	}
	var src lines
	for d := range 6 {
		src = append(src, burst(day.Add(time.Duration(d-7)*24*time.Hour+time.Duration(3+d)*time.Hour), 60)...)
	}
	src = append(src, burst(day.Add(-24*time.Hour+9*time.Hour), 30)...)
	src = append(src, burst(day.Add(9*time.Hour), 50)...)
	src = append(src, burst(day.Add(15*time.Hour), 400)...)
	sort.Slice(src, func(i, j int) bool { return src[i].T.Before(src[j].T) })

	restart := day.Add(8 * time.Hour)
	before := intake(src, day.Add(-7*24*time.Hour-time.Minute), day)
	evaluate(t, before, day, restart)
	templates, known := before.State()
	snap, err := before.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	newIntake := func() *detect.Intake {
		in := detect.NewIntake(settings(), src, []config.Scope{{Name: "all", Logs: `{host="a"}`}}, inventory.NewMapping(config.Entities{Preset: "compose"}))
		in.Restore(templates, known)
		return in
	}

	warm := newIntake()
	readTo, why := warm.RestoreSnapshot(snap)
	if why != "" || !readTo.Equal(restart) {
		t.Fatalf("restored to %v: %q", readTo, why)
	}
	if err := warm.Seed(context.Background(), readTo, restart); err != nil {
		t.Fatal(err)
	}
	if res := evaluate(t, warm, restart, day.Add(24*time.Hour)); len(res.Opened) != 1 || res.Opened[0].Start.Before(day.Add(15*time.Hour)) {
		t.Errorf("restarted from a snapshot, opened %+v; want only the burst at 15:00", res.Opened)
	}

	cold := newIntake()
	if err := cold.Seed(context.Background(), restart.Add(-24*time.Hour), restart); err != nil {
		t.Fatal(err)
	}
	if res := evaluate(t, cold, restart, day.Add(24*time.Hour)); len(res.Opened) != 2 {
		t.Errorf("restarted by reading a day, opened %+v; the test wants the usual burst at 09:00 to look high too", res.Opened)
	}

	// Rates from other scopes aren't used.
	other := detect.NewIntake(settings(), src, []config.Scope{{Name: "all", Logs: `{host="b"}`}}, inventory.NewMapping(config.Entities{Preset: "compose"}))
	if _, why := other.RestoreSnapshot(snap); why != "the scopes or the entity settings changed" {
		t.Errorf("rates restored into other scopes: %q", why)
	}
}

// TestRestartKeepsOpenSignals restarts in the middle of a spike from a snapshot saved at the stop: the signal
// open then goes on with its start, and closes once, when the spike ends. Forgotten with KeepActive, as when no
// candidate went on with it, it opens again as new after the restart.
func TestRestartKeepsOpenSignals(t *testing.T) {
	spikeAt := day.Add(14 * time.Hour)
	src := synth{"load": {{labels: hostA, f: func(t time.Time) (float64, bool) {
		v := daily(t, helsinki)
		if !t.Before(spikeAt) && t.Before(spikeAt.Add(time.Hour)) {
			v *= 3
		}
		return v, true
	}}}}
	signals := []config.Signal{signal("load", config.DetectorDeviation)}
	stop := spikeAt.Add(30 * time.Minute)
	before := engine(src, signals)
	evaluateLive(t, before, day.Add(6*time.Hour), stop)
	open := before.Active()
	if len(open) != 1 {
		t.Fatalf("open at the stop: %+v", open)
	}
	snaps, err := before.Snapshots()
	if err != nil {
		t.Fatal(err)
	}

	warm := engine(src, signals)
	if r := warm.Restore(context.Background(), snaps, stop); r.Active != 1 {
		t.Fatalf("restored %+v", r)
	}
	kept := warm.KeepActive(func(s detect.Signal) bool { return s.ID == open[0].ID && s.Start.Equal(open[0].Start) })
	if len(kept) != 1 {
		t.Fatalf("kept %+v", kept)
	}
	got := evaluateLive(t, warm, stop, day.Add(17*time.Hour))
	if len(got.Opened) != 0 || len(got.Closed) != 1 || !got.Closed[0].Start.Equal(open[0].Start) || got.Closed[0].End.Before(spikeAt.Add(time.Hour)) {
		t.Errorf("after a restart that kept it: opened %+v, closed %+v", got.Opened, got.Closed)
	}

	forgot := engine(src, signals)
	forgot.Restore(context.Background(), snaps, stop)
	if kept := forgot.KeepActive(func(detect.Signal) bool { return false }); len(kept) != 0 || len(forgot.Active()) != 0 {
		t.Fatalf("forgotten, still kept %+v", kept)
	}
	got = evaluateLive(t, forgot, stop, day.Add(17*time.Hour))
	if len(got.Opened) != 1 || got.Opened[0].Start.Before(stop) {
		t.Errorf("after a restart that forgot it: opened %+v", got.Opened)
	}
}
