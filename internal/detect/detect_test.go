package detect_test

import (
	"context"
	"errors"
	"hash/fnv"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/tracing"
	"github.com/Scrin/detective/internal/tracing/tracingtest"
)

// synth is a metrics source whose series are functions of time, keyed by query.
type synth map[string][]gen

type gen struct {
	labels map[string]string
	f      func(t time.Time) (float64, bool)
}

func (s synth) Range(_ context.Context, q string, start, end time.Time, step time.Duration) ([]query.Series, error) {
	if strings.HasPrefix(q, "count(") {
		return []query.Series{{Points: []query.Point{{T: start, V: 1}}}}, nil
	}
	var out []query.Series
	for _, g := range s[q] {
		qs := query.Series{Labels: g.labels}
		for t := start; !t.After(end); t = t.Add(step) {
			if v, ok := g.f(t); ok {
				qs.Points = append(qs.Points, query.Point{T: t, V: v})
			}
		}
		if len(qs.Points) > 0 {
			out = append(out, qs)
		}
	}
	return out, nil
}

// noise is deterministic in t, between -0.5 and 0.5, so results don't depend on query order.
func noise(t time.Time) float64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(t.UTC().Format(time.RFC3339)))
	return float64(h.Sum64()%10000)/10000 - 0.5
}

// daily is a value with a daily cycle peaking mid-afternoon, plus noise.
func daily(t time.Time, loc *time.Location) float64 {
	l := t.In(loc)
	hour := float64(l.Hour()) + float64(l.Minute())/60
	return 100 + 40*math.Sin((hour-9)/24*2*math.Pi) + 4*noise(t)
}

var (
	helsinki, _ = time.LoadLocation("Europe/Helsinki")
	// The test day starts after the 2026-10-25 DST change, so baselines span it.
	day   = time.Date(2026, 10, 28, 0, 0, 0, 0, helsinki)
	hostA = map[string]string{"host": "a", "job": "node"}
)

func settings() detect.Settings {
	s := detect.NewSettings(config.DefaultDetect(), helsinki, time.Minute)
	s.BaselineDays = 7
	return s
}

func run(t *testing.T, src synth, signals []config.Signal, from, to time.Time) (detect.Result, *detect.Engine) {
	t.Helper()
	mapping := inventory.NewMapping(config.Entities{Preset: "compose"})
	e := detect.New(settings(), detect.Sources{Metrics: src, Logs: src}, mapping, signals, nil)
	var all detect.Result
	for cur := from; cur.Before(to); cur = cur.Add(6 * time.Hour) {
		end := cur.Add(6 * time.Hour)
		if end.After(to) {
			end = to
		}
		r := e.Evaluate(context.Background(), cur, end)
		for _, err := range r.Errors {
			t.Fatal(err)
		}
		all.Opened = append(all.Opened, r.Opened...)
		all.Closed = append(all.Closed, r.Closed...)
		all.Changes = append(all.Changes, r.Changes...)
		all.HeldBack = append(all.HeldBack, r.HeldBack...)
		all.SeriesEvents = append(all.SeriesEvents, r.SeriesEvents...)
		all.Signals = append(all.Signals, r.Signals...)
	}
	return all, e
}

func signal(name string, detectors ...string) config.Signal {
	return config.Signal{Name: name, PromQL: name, Detectors: detectors, Direction: config.DirectionBoth, Restart: config.RestartStartTime, Limit: 1}
}

func TestDeviationIgnoresTheDailyCycleAndCatchesASpike(t *testing.T) {
	spikeAt := day.Add(14 * time.Hour)
	src := synth{"load": {{labels: hostA, f: func(t time.Time) (float64, bool) {
		v := daily(t, helsinki)
		if !t.Before(spikeAt) && t.Before(spikeAt.Add(30*time.Minute)) {
			v *= 3
		}
		return v, true
	}}}}
	res, _ := run(t, src, []config.Signal{signal("load", config.DetectorDeviation)}, day, day.Add(24*time.Hour))
	if len(res.Opened) != 1 {
		t.Fatalf("opened %d signals, want 1: %+v", len(res.Opened), res.Opened)
	}
	s := res.Opened[0]
	if s.Start.Before(spikeAt) || s.Start.After(spikeAt.Add(5*time.Minute)) || s.Entity.Scope.Value != "a" {
		t.Errorf("signal = %+v", s)
	}
	if len(res.Closed) != 1 || res.Closed[0].End.Before(spikeAt.Add(30*time.Minute)) || res.Closed[0].Score < 6 {
		t.Errorf("closed = %+v", res.Closed)
	}
	if !strings.Contains(res.Closed[0].Summary, "above its usual") {
		t.Errorf("summary = %q", res.Closed[0].Summary)
	}
}

// A one-minute burst of log lines shows through the 5m log window for 5 evaluations. That's one more than a moment
// shows through the 4m metric window, so log signals need one more evaluation than persist.
func TestLogWindowBurstNeedsLongerPersistence(t *testing.T) {
	burst := func(t time.Time) (float64, bool) {
		v := daily(t, helsinki)
		if at := day.Add(14 * time.Hour); !t.Before(at) && t.Before(at.Add(5*time.Minute)) {
			v *= 3
		}
		return v, true
	}
	src := synth{"requests[4m]": {{labels: hostA, f: burst}}, `lines[5m]`: {{labels: hostA, f: burst}}}
	// Both placeholder spellings: <window>, and {{window}} for configs that aren't templates themselves.
	metric := signal("requests", config.DetectorDeviation)
	metric.PromQL = "requests[<window>]"
	logs := signal("lines", config.DetectorDeviation)
	logs.PromQL, logs.LogQL = "", "lines[{{window}}]"
	res, _ := run(t, src, []config.Signal{metric, logs}, day, day.Add(24*time.Hour))
	if len(res.Opened) != 1 || res.Opened[0].Name != "requests" {
		t.Fatalf("opened %+v, want the metric signal alone", res.Opened)
	}
}

// Docker's journald driver labels a container's lines with its ID, which changes when the container is recreated.
// The log series continues per container, so the recreated one keeps its history and a later flood stands out.
func TestRecreatedContainerKeepsItsLogHistory(t *testing.T) {
	recreated, flood := day.Add(-36*time.Hour), day.Add(14*time.Hour)
	labels := func(id string) map[string]string {
		return map[string]string{"host": "a", "compose_project": "shop", "container_name": "api", "syslog_identifier": id}
	}
	src := synth{"lines[5m]": {
		{labels: labels("0123456789ab"), f: func(t time.Time) (float64, bool) { return daily(t, helsinki), t.Before(recreated) }},
		{labels: labels("ba9876543210"), f: func(t time.Time) (float64, bool) {
			v := daily(t, helsinki)
			if !t.Before(flood) && t.Before(flood.Add(30*time.Minute)) {
				v *= 3
			}
			return v, !t.Before(recreated)
		}},
	}}
	logs := signal("lines", config.DetectorDeviation)
	logs.PromQL, logs.LogQL = "", "lines[{{window}}]"
	res, _ := run(t, src, []config.Signal{logs}, day, day.Add(24*time.Hour))
	if len(res.Opened) != 1 || res.Opened[0].Labels["syslog_identifier"] != "" || res.Opened[0].Entity.Workload.Value != "api" {
		t.Fatalf("opened %+v, want one signal for the container, without its ID", res.Opened)
	}
}

// min_relative is a factor either way: 1 lets a fall to a tenth count, where a share of the usual value would need
// the volume to reach zero.
func TestDropCountsWithoutReachingZero(t *testing.T) {
	cut := day.Add(10 * time.Hour)
	src := synth{"volume": {{labels: hostA, f: func(t time.Time) (float64, bool) {
		if !t.Before(cut) {
			return daily(t, helsinki) / 10, true
		}
		return daily(t, helsinki), true
	}}}}
	s := signal("volume", config.DetectorDeviation)
	s.MinRelative = 1
	res, _ := run(t, src, []config.Signal{s}, day, day.Add(24*time.Hour))
	if len(res.Opened) != 1 || !strings.Contains(res.Opened[0].Summary, "below its usual low") {
		t.Fatalf("opened %+v, want the drop", res.Opened)
	}
}

// A lasting change is reported once: after six hours the deviation ends, and it stays quiet while the new level
// holds, rather than staying open for the days the baseline takes to follow. Brief returns to the old level, ten
// minutes every two hours, don't report it again.
func TestLastingChangeEndsAfterSixHours(t *testing.T) {
	from := day.Add(6 * time.Hour)
	src := synth{"level": {{labels: hostA, f: func(t time.Time) (float64, bool) {
		if !t.Before(from) && t.Sub(from)%(2*time.Hour) >= 10*time.Minute {
			return 3 * daily(t, helsinki), true
		}
		return daily(t, helsinki), true
	}}}}
	res, _ := run(t, src, []config.Signal{signal("level", config.DetectorDeviation)}, day, day.Add(24*time.Hour))
	settled := from.Add(6*time.Hour + 15*time.Minute)
	if len(res.Opened) == 0 || len(res.Closed) != len(res.Opened) {
		t.Fatalf("opened %d and closed %d, want the change, ended", len(res.Opened), len(res.Closed))
	}
	for _, s := range res.Opened {
		if s.Start.After(settled) {
			t.Errorf("a deviation started at %s, after the change had settled", s.Start)
		}
	}
	if !slices.Contains(res.SeriesEvents, detect.SeriesSettled) {
		t.Errorf("series events = %v, want the deviation settling", res.SeriesEvents)
	}
	if end := res.Closed[len(res.Closed)-1].End; end.After(settled) {
		t.Errorf("the last deviation ended at %s, want by %s", end, settled)
	}
}

// TestSettledLevelStaysQuiet: a level that stays, after settling, isn't reported again the next morning, though it
// falls within the usual range at night, when a nightly job used to reach it; once the series is really back, at
// its old pattern for an hour, the same step is reported when it comes again.
func TestSettledLevelStaysQuiet(t *testing.T) {
	step, back, again := day.Add(10*time.Hour), day.Add(36*time.Hour), day.Add(58*time.Hour)
	old := func(t time.Time) float64 {
		if t.In(helsinki).Hour() < 4 {
			return 3 // the nightly job
		}
		return 1
	}
	src := synth{"level": {{labels: hostA, f: func(t time.Time) (float64, bool) {
		if (!t.Before(step) && t.Before(back)) || !t.Before(again) {
			return 3, true
		}
		return old(t), true
	}}}}
	res, _ := run(t, src, []config.Signal{signal("level", config.DetectorDeviation)}, day, day.Add(72*time.Hour))
	var starts []time.Time
	for _, sig := range res.Opened {
		starts = append(starts, sig.Start)
	}
	if len(starts) != 2 || starts[0].Before(step) || starts[0].After(step.Add(30*time.Minute)) ||
		starts[1].Before(again) || starts[1].After(again.Add(30*time.Minute)) {
		t.Errorf("deviations started at %v, want once after the step at %s and once after it came again at %s", starts, step, again)
	}
	if !slices.Contains(res.SeriesEvents, detect.SeriesSettled) || !slices.Contains(res.SeriesEvents, detect.SeriesRearmed) {
		t.Errorf("series events = %v, want it settling and, once back, re-armed", res.SeriesEvents)
	}
}

// TestKeptLevelIsntReportedEachMorning: a series busy most of the day and quiet in the mornings steps up, which is
// reported, and then keeps a level that's usual most of the day but not in the quiet mornings. It isn't reported
// again each morning: it's the level its last deviation began. A series that's quiet every night but doesn't quiet
// down one night is reported: its level was usual when it began.
func TestKeptLevelIsntReportedEachMorning(t *testing.T) {
	step := day.Add(14 * time.Hour)
	stepped := synth{"mem": {{labels: hostA, f: func(t time.Time) (float64, bool) {
		switch h := t.In(helsinki).Hour(); {
		case !t.Before(step) && t.Before(step.Add(40*time.Minute)):
			return 2.3, true
		case !t.Before(step):
			return 1.5, true
		case h >= 8 && h < 12:
			return 1, true
		default:
			return 1.6, true
		}
	}}}}
	res, _ := run(t, stepped, []config.Signal{signal("mem", config.DetectorDeviation)}, day, day.Add(96*time.Hour))
	if len(res.Opened) != 1 || res.Opened[0].Start.Before(step) || res.Opened[0].Start.After(step.Add(15*time.Minute)) {
		var starts []time.Time
		for _, sig := range res.Opened {
			starts = append(starts, sig.Start)
		}
		t.Errorf("deviations started at %v, want only the step at %s", starts, step)
	}
	if !slices.ContainsFunc(res.HeldBack, func(n detect.NearMiss) bool { return n.Reason == detect.HeldLasting }) {
		t.Errorf("held back %+v, want the mornings held back as a kept level", res.HeldBack)
	}

	awake := day.Add(48 * time.Hour)
	undipped := synth{"cpu": {{labels: hostA, f: func(t time.Time) (float64, bool) {
		if t.In(helsinki).Hour() < 6 && (t.Before(awake) || !t.Before(awake.Add(6*time.Hour))) {
			return 0.5, true
		}
		return 1.6, true
	}}}}
	res, _ = run(t, undipped, []config.Signal{signal("cpu", config.DetectorDeviation)}, day, day.Add(72*time.Hour))
	if len(res.Opened) != 1 || res.Opened[0].Start.Before(awake) || res.Opened[0].Start.After(awake.Add(30*time.Minute)) {
		t.Errorf("opened %+v, want the night it didn't quiet down, from %s", res.Opened, awake)
	}
}

// TestKeptLevelThatGrowsIsReported: a leak on a series whose usual range is wide most of the day and narrow in its
// quiet mornings, rising a tenth a day: once it's far enough past the mornings' usual range to be reported, it's
// reported again the next morning, grown past what was reported, not held back as a kept level.
func TestKeptLevelThatGrowsIsReported(t *testing.T) {
	leak := day.Add(20 * time.Hour)
	src := synth{"mem": {{labels: hostA, f: func(t time.Time) (float64, bool) {
		switch h := t.In(helsinki).Hour(); {
		case !t.Before(leak):
			return 1.2 + 0.1*t.Sub(leak).Hours()/24, true
		case h >= 8 && h < 12:
			return 1, true
		default:
			return 1.6, true
		}
	}}}}
	res, _ := run(t, src, []config.Signal{signal("mem", config.DetectorDeviation)}, day, day.Add(96*time.Hour))
	days := map[string]bool{}
	for _, sig := range res.Opened {
		days[sig.Start.Format("01-02")] = true
	}
	if len(days) < 2 {
		t.Errorf("deviations started on %v, want the leak reported again on a later morning, grown", slices.Sorted(maps.Keys(days)))
	}
}

// TestSettledLeakIsReportedAgain: a step that lasts settles as the series' new level, though it opened with a spike;
// a leak from there, creeping up for days, is reported again once twice as far past the usual range as the step
// went on average, the spike hardly counting, and settles again.
func TestSettledLeakIsReportedAgain(t *testing.T) {
	step, creep := day.Add(10*time.Hour), day.Add(18*time.Hour)
	src := synth{"mem": {{labels: hostA, f: func(t time.Time) (float64, bool) {
		switch {
		case t.Before(step):
			return 1, true
		case t.Before(step.Add(40 * time.Minute)):
			return 4, true
		case t.Before(creep):
			return 2, true
		default:
			return 2 + 0.05*t.Sub(creep).Hours(), true
		}
	}}}}
	res, _ := run(t, src, []config.Signal{signal("mem", config.DetectorDeviation)}, day, day.Add(72*time.Hour))
	var starts []time.Time
	for _, sig := range res.Opened {
		starts = append(starts, sig.Start)
	}
	// The step went 1.22 past the usual high of 1 on average over its six hours (3 for 40 minutes, then 1): twice
	// that is 3.44, 29 hours into the creep. Twice the spike's 3 would be 7, days away.
	if len(starts) != 2 || starts[0].Sub(step) > 15*time.Minute || starts[1].Before(creep.Add(27*time.Hour)) || starts[1].After(creep.Add(31*time.Hour)) {
		t.Errorf("deviations started at %v, want the step at %s and the leak again about %s", starts, step, creep.Add(29*time.Hour))
	}
	settles := 0
	for _, e := range res.SeriesEvents {
		if e == detect.SeriesSettled {
			settles++
		}
	}
	if !slices.Contains(res.SeriesEvents, detect.SeriesGrown) || settles < 2 {
		t.Errorf("series events = %v, want it settling, growing past it, and settling again", res.SeriesEvents)
	}
}

func TestNightlyJobAcrossDST(t *testing.T) {
	// A job runs at 03:00 local time every night. After the DST change it's at a different UTC hour, and the
	// baseline still lines it up because it's measured in local time.
	src := synth{"io": {{labels: hostA, f: func(t time.Time) (float64, bool) {
		l := t.In(helsinki)
		v := 10 + noise(t)
		if l.Hour() == 3 && l.Minute() < 40 {
			v = 90 + noise(t)
		}
		return v, true
	}}}}
	res, _ := run(t, src, []config.Signal{signal("io", config.DetectorDeviation, config.DetectorShift)}, day, day.Add(24*time.Hour))
	if len(res.Opened) != 0 {
		t.Errorf("the nightly job raised signals: %+v", res.Opened)
	}
}

func TestShift(t *testing.T) {
	at := day.Add(10 * time.Hour)
	src := synth{"mem": {{labels: hostA, f: func(t time.Time) (float64, bool) {
		if t.Before(at) {
			return 100 + noise(t), true
		}
		return 160 + noise(t), true
	}}}}
	sig := signal("mem", config.DetectorShift)
	sig.MinDelta = 10
	res, _ := run(t, src, []config.Signal{sig}, day, day.Add(24*time.Hour))
	if len(res.Opened) != 1 || res.Opened[0].Detector != "shift" {
		t.Fatalf("opened = %+v", res.Opened)
	}
	if s := res.Opened[0]; s.Start.Before(at) || s.Start.After(at.Add(40*time.Minute)) {
		t.Errorf("shift found at %s, change was at %s", s.Start, at)
	}
	// Once the new level fills the reference window, it's the new normal.
	if len(res.Closed) != 1 || !strings.Contains(res.Closed[0].Summary, "rose to") {
		t.Errorf("closed = %+v", res.Closed)
	}
}

// TestNearMissesCounted checks that a shift held back before it's consistent is a near miss, counted once with its
// reason, and that the result says what the evaluation watched.
func TestNearMissesCounted(t *testing.T) {
	at := day.Add(10 * time.Hour)
	src := synth{"mem": {{labels: hostA, f: func(t time.Time) (float64, bool) {
		if t.Before(at) {
			return 100 + noise(t), true
		}
		return 160 + noise(t), true
	}}}}
	sig := signal("mem", config.DetectorShift)
	sig.MinDelta = 10
	res, _ := run(t, src, []config.Signal{sig}, day, day.Add(24*time.Hour))
	if len(res.Opened) != 1 {
		t.Fatalf("opened = %+v", res.Opened)
	}
	if len(res.HeldBack) != 1 || res.HeldBack[0] != (detect.NearMiss{Detector: config.DetectorShift, Reason: detect.HeldInconsistent}) {
		t.Errorf("near misses = %+v, want the shift held back once while it wasn't consistent yet", res.HeldBack)
	}
	if len(res.Signals) != 4 || res.Signals[0].Name != "mem" || res.Signals[0].Series != 1 {
		t.Errorf("signal stats = %+v, want mem's one series in each of the four evaluations", res.Signals)
	}
}

func TestSaturation(t *testing.T) {
	// 50% full, filling 2 percentage points an hour from the test day on: full 25 hours later.
	src := synth{"disk": {{labels: map[string]string{"host": "a", "mountpoint": "/data"}, f: func(t time.Time) (float64, bool) {
		v := 0.5
		if t.After(day) {
			v += 0.02 * t.Sub(day).Hours()
		}
		return math.Min(v, 1), true
	}}}}
	sig := signal("disk", config.DetectorSaturation)
	sig.Keep = []string{"mountpoint"}
	sig.Unit = "ratio"
	res, e := run(t, src, []config.Signal{sig}, day, day.Add(24*time.Hour))
	if len(res.Opened) != 1 {
		t.Fatalf("opened = %+v", res.Opened)
	}
	if s := res.Opened[0]; s.Start.Before(day.Add(3*time.Hour)) || s.Start.After(day.Add(8*time.Hour)) || s.Critical {
		t.Errorf("forecast signal = %+v", s)
	}
	active := e.Active()
	if len(active) != 1 || !active[0].Critical || !strings.Contains(active[0].Summary, "mountpoint=/data") {
		t.Errorf("an hour from full it should be critical: %+v", active)
	}
}

// TestFastFill: a disk that fills in about an hour after days flat is caught from the last hour's climb, critical,
// before it's full; an hour's burst that then levels off far from full isn't taken for a fill a few hours away.
func TestFastFill(t *testing.T) {
	fill := day.Add(6 * time.Hour)
	src := synth{"disk": {
		{labels: map[string]string{"host": "a", "mountpoint": "/fast"}, f: func(t time.Time) (float64, bool) {
			if t.Before(fill) {
				return 0.5, true
			}
			return math.Min(0.5+0.4*t.Sub(fill).Hours(), 1), true
		}},
		{labels: map[string]string{"host": "a", "mountpoint": "/burst"}, f: func(t time.Time) (float64, bool) {
			if t.Before(fill) {
				return 0.5, true
			}
			return 0.5 + 0.1*math.Min(t.Sub(fill).Hours(), 1), true
		}},
	}}
	sig := signal("disk", config.DetectorSaturation)
	sig.Keep = []string{"mountpoint"}
	sig.Unit = "ratio"
	res, _ := run(t, src, []config.Signal{sig}, day, day.Add(12*time.Hour))
	var fast *detect.Signal
	for i, s := range res.Opened {
		switch {
		case s.Labels["mountpoint"] == "/fast" && fast == nil:
			fast = &res.Opened[i]
		case s.Labels["mountpoint"] == "/burst" && strings.Contains(s.Summary, "over the last 1h"):
			t.Errorf("the hour's burst opened %+v from the last hour's climb", s)
		}
	}
	if fast == nil || fast.Start.After(fill.Add(time.Hour)) || !fast.Critical || !strings.Contains(fast.Summary, "over the last 1h") {
		t.Errorf("the fast fill's first signal = %+v, want it critical from the last hour's climb, before it's full", fast)
	}
}

// TestJumpIsNotAFill: a disk that jumped once, as when a deploy pulls images, and then stayed isn't filling, though a
// line fits it half a window later; that's a near miss. One that jumped to full is a problem all the same, and one
// that fills in steps is still filling.
func TestJumpIsNotAFill(t *testing.T) {
	jump := day.Add(6 * time.Hour)
	mount := func(name string, f func(hours float64) float64) gen {
		return gen{labels: map[string]string{"host": "a", "mountpoint": name}, f: func(t time.Time) (float64, bool) {
			return math.Min(0.41+f(math.Max(t.Sub(jump).Hours(), 0)), 1), true
		}}
	}
	src := synth{"disk": {
		mount("/images", func(h float64) float64 { return 0.16 * math.Min(h/0.4, 1) }),
		mount("/full", func(h float64) float64 { return 0.6 * math.Min(h/0.1, 1) }),
		mount("/steps", func(h float64) float64 { return 0.05 * math.Floor(h) }),
	}}
	sig := signal("disk", config.DetectorSaturation)
	sig.Keep = []string{"mountpoint"}
	sig.Unit = "ratio"
	res, _ := run(t, src, []config.Signal{sig}, day, day.Add(20*time.Hour))
	opened := map[string]int{}
	for _, s := range res.Opened {
		opened[s.Labels["mountpoint"]]++
	}
	if opened["/images"] != 0 || opened["/full"] != 1 || opened["/steps"] != 1 {
		t.Errorf("opened %v, want one for /full and /steps and none for /images: %+v", opened, res.Opened)
	}
	if !slices.Contains(res.HeldBack, detect.NearMiss{Detector: config.DetectorSaturation, Reason: detect.HeldLevelled}) {
		t.Errorf("held back %+v, want the jump held back as levelled off", res.HeldBack)
	}
}

// TestFullDiskStaysSignalled: a disk that fills in about an hour and stays full keeps one signal open, critical and
// saying it's full, until it's freed; it isn't ended once full and flat, when no line rises any more. A disk already
// full and flat opens nothing.
func TestFullDiskStaysSignalled(t *testing.T) {
	fill, freed := day.Add(6*time.Hour), day.Add(16*time.Hour)
	src := synth{"disk": {
		{labels: map[string]string{"host": "a", "mountpoint": "/fills"}, f: func(t time.Time) (float64, bool) {
			switch {
			case t.Before(fill) || !t.Before(freed):
				return 0.5, true
			default:
				return math.Min(0.5+0.4*t.Sub(fill).Hours(), 1), true
			}
		}},
		{labels: map[string]string{"host": "a", "mountpoint": "/archive"}, f: func(time.Time) (float64, bool) { return 0.995, true }},
	}}
	sig := signal("disk", config.DetectorSaturation)
	sig.Keep = []string{"mountpoint"}
	sig.Unit = "ratio"
	res, _ := run(t, src, []config.Signal{sig}, day, day.Add(20*time.Hour))
	if len(res.Opened) != 1 || res.Opened[0].Labels["mountpoint"] != "/fills" || len(res.Closed) != 1 {
		t.Fatalf("opened %+v, closed %+v: want one signal for the disk that fills, ended", res.Opened, res.Closed)
	}
	if c := res.Closed[0]; c.End.Before(freed) || c.End.After(freed.Add(15*time.Minute)) || !c.Critical || !strings.Contains(c.Summary, "it's full") {
		t.Errorf("the signal %+v, want it critical, full, and open until the disk was freed at %s", c, freed)
	}
}

func TestAbsence(t *testing.T) {
	gone := day.Add(12 * time.Hour)
	src := synth{"up": {
		{labels: map[string]string{"host": "a", "job": "node", "instance": "a:9100"}, f: func(t time.Time) (float64, bool) { return 1, t.Before(gone) }},
		{labels: map[string]string{"host": "b", "job": "node", "instance": "b:9100"}, f: func(t time.Time) (float64, bool) { return 1, true }},
		// A series that only ever showed up briefly isn't missed.
		{labels: map[string]string{"host": "c", "job": "node", "instance": "c:9100"}, f: func(t time.Time) (float64, bool) {
			return 1, t.After(day.Add(-2*time.Hour)) && t.Before(day.Add(time.Hour))
		}},
	}}
	sig := signal("up", config.DetectorAbsence)
	sig.Keep = []string{"job", "instance"}
	res, _ := run(t, src, []config.Signal{sig}, day, day.Add(24*time.Hour))
	if len(res.Opened) != 1 || res.Opened[0].Labels["instance"] != "a:9100" {
		t.Fatalf("opened = %+v", res.Opened)
	}
	if s := res.Opened[0]; !s.Start.Equal(gone) {
		t.Errorf("start = %s, want %s", s.Start, gone)
	}
}

func TestRestartsAndCrashLoop(t *testing.T) {
	loopAt := day.Add(9 * time.Hour)
	starts := []time.Time{day.Add(-30 * 24 * time.Hour), day.Add(2 * time.Hour), loopAt, loopAt.Add(5 * time.Minute), loopAt.Add(11 * time.Minute)}
	src := synth{"start": {{labels: map[string]string{"host": "a", "compose_project": "shop", "container_name": "api"}, f: func(t time.Time) (float64, bool) {
		var cur time.Time
		for _, s := range starts {
			if !s.After(t) {
				cur = s
			}
		}
		return float64(cur.Unix()), true
	}}}}
	res, _ := run(t, src, []config.Signal{signal("start", config.DetectorRestart)}, day, day.Add(24*time.Hour))
	if len(res.Changes) != 4 {
		t.Errorf("changes = %d, want 4: %+v", len(res.Changes), res.Changes)
	}
	if len(res.Opened) != 1 || !res.Opened[0].Start.Equal(loopAt) || res.Opened[0].Entity.Workload.Value != "api" {
		t.Fatalf("opened = %+v", res.Opened)
	}
	if len(res.Closed) != 1 || !strings.Contains(res.Closed[0].Summary, "restarted 3 times") {
		t.Errorf("closed = %+v", res.Closed)
	}
}

func TestHealthSkipsChronicConditions(t *testing.T) {
	burst := day.Add(15 * time.Hour)
	src := synth{"dropped": {
		{labels: map[string]string{"host": "a", "reason": "rate_limited"}, f: func(t time.Time) (float64, bool) {
			return 5, !t.Before(burst) && t.Before(burst.Add(20*time.Minute))
		}},
		{labels: map[string]string{"host": "b", "reason": "line_too_long"}, f: func(t time.Time) (float64, bool) { return 0.1, true }},
	}}
	sig := signal("dropped", config.DetectorHealth)
	sig.Keep = []string{"reason"}
	res, _ := run(t, src, []config.Signal{sig}, day, day.Add(24*time.Hour))
	if len(res.Opened) != 1 || res.Opened[0].Labels["reason"] != "rate_limited" || !strings.Contains(res.Opened[0].Summary, "reason=rate_limited") {
		t.Fatalf("opened = %+v", res.Opened)
	}
}

func TestRequireDropsUnplacedSeries(t *testing.T) {
	src := synth{"cpu": {
		{labels: map[string]string{"host": "a", "id": "/"}, f: func(t time.Time) (float64, bool) { return 1, true }},
		{labels: map[string]string{"host": "a", "container_name": "api"}, f: func(t time.Time) (float64, bool) { return 1, true }},
	}}
	sig := signal("cpu", config.DetectorAbsence)
	sig.Require = "workload"
	_, e := run(t, src, []config.Signal{sig}, day, day.Add(time.Hour))
	if got := e.Names(); len(got) != 1 {
		t.Fatalf("names = %v", got)
	}
	// Nothing to assert on directly beyond no panic and no signals; the unplaced series is simply not tracked.
}

func TestCatalogue(t *testing.T) {
	cat := detect.Catalogue()
	if len(cat) < 20 {
		t.Fatalf("catalogue has %d signals", len(cat))
	}
	custom := config.Signal{Name: "node_cpu", PromQL: "x"}
	got, err := detect.Signals([]config.Signal{custom, {Name: "extra", PromQL: "y"}}, []string{"span_requests"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(cat) || got[0].PromQL != "x" || got[len(got)-1].Name != "extra" {
		t.Errorf("custom signals not merged: %d signals, first %+v", len(got), got[0])
	}
	if _, err := detect.Signals(nil, []string{"nope"}); err == nil {
		t.Error("unknown name in disable accepted")
	}
}

func TestRecreatedContainerIsNotAbsent(t *testing.T) {
	at := day.Add(12 * time.Hour)
	src := synth{"cpu": {
		{labels: map[string]string{"host": "a", "compose_project": "db", "container_name": "postgres"}, f: func(t time.Time) (float64, bool) { return 1, t.Before(at) }},
		{labels: map[string]string{"host": "a", "compose_project": "db", "container_name": "3eed0402fad8_postgres"}, f: func(t time.Time) (float64, bool) {
			return 1, !t.Before(at.Add(2 * time.Minute))
		}},
	}}
	sig := signal("cpu", config.DetectorAbsence)
	sig.Require = "workload"
	res, _ := run(t, src, []config.Signal{sig}, day, day.Add(24*time.Hour))
	if len(res.Opened) != 0 {
		t.Errorf("a recreated container counted as absent: %+v", res.Opened)
	}
}

func TestNearFlatFilesystemIsNotFull(t *testing.T) {
	// Barely used and creeping up by a few inodes: the trend's time to full is centuries, not "now".
	src := synth{"inodes": {{labels: map[string]string{"host": "a", "mountpoint": "/"}, f: func(t time.Time) (float64, bool) {
		return 0.0001 + 1e-12*float64(t.Unix()-day.Unix()), true
	}}}}
	res, _ := run(t, src, []config.Signal{signal("inodes", config.DetectorSaturation)}, day, day.Add(12*time.Hour))
	if len(res.Opened) != 0 {
		t.Errorf("near-flat trend forecast as full: %+v", res.Opened)
	}
}

func TestVersionChangesAndReloads(t *testing.T) {
	bump := day.Add(8 * time.Hour)
	reload := day.Add(16 * time.Hour)
	base := map[string]string{"host": "a", "job": "loki", "component": "loki"}
	with := func(v string) map[string]string {
		l := map[string]string{"version": v}
		for k, x := range base {
			l[k] = x
		}
		return l
	}
	src := synth{
		"build": {
			{labels: with("3.5.0"), f: func(t time.Time) (float64, bool) { return 1, t.Before(bump.Add(time.Minute)) }},
			{labels: with("3.6.1"), f: func(t time.Time) (float64, bool) { return 1, !t.Before(bump) }},
		},
		"reload": {{labels: map[string]string{"host": "a", "job": "prometheus"}, f: func(t time.Time) (float64, bool) {
			if t.Before(reload) {
				return float64(day.Add(-48 * time.Hour).Unix()), true
			}
			return float64(reload.Unix()), true
		}}},
	}
	build := signal("build", config.DetectorVersion)
	build.VersionLabel = "version"
	build.Keep = []string{"component"}
	res, _ := run(t, src, []config.Signal{build, signal("reload", config.DetectorReload)}, day, day.Add(24*time.Hour))
	if len(res.Opened) != 0 || len(res.Changes) != 2 {
		t.Fatalf("opened %d signals, changes %+v", len(res.Opened), res.Changes)
	}
	v, r := res.Changes[0], res.Changes[1]
	if v.Kind != detect.ChangeVersion || !v.At.Equal(bump.Add(time.Minute)) || !strings.Contains(v.Detail, "from 3.5.0 to 3.6.1") {
		t.Errorf("version change = %+v", v)
	}
	if r.Kind != detect.ChangeReload || !r.At.Equal(reload) {
		t.Errorf("reload = %+v", r)
	}
}

// TestEvaluationSpans traces each signal of an evaluation in a span of its own, under the evaluation's, with the
// signals that opened and closed as events.
func TestEvaluationSpans(t *testing.T) {
	rec := tracingtest.Record(t)
	spikeAt := day.Add(14 * time.Hour)
	src := synth{"load": {{labels: hostA, f: func(t time.Time) (float64, bool) {
		v := daily(t, helsinki)
		if !t.Before(spikeAt) && t.Before(spikeAt.Add(30*time.Minute)) {
			v *= 3
		}
		return v, true
	}}}}
	mapping := inventory.NewMapping(config.Entities{Preset: "compose"})
	e := detect.New(settings(), detect.Sources{Metrics: src}, mapping, []config.Signal{signal("load", config.DetectorDeviation), signal("quiet", config.DetectorDeviation)}, nil)
	ctx, ev := tracing.Start(t.Context(), tracing.EvaluationSpan)
	e.Evaluate(ctx, day, day.Add(24*time.Hour))
	ev.End()
	for _, name := range []string{"detect load", "detect quiet"} {
		s := tracingtest.Named(rec, name)
		if len(s) != 1 || s[0].Parent().SpanID() != ev.SpanContext().SpanID() || tracingtest.Attr(s[0], "detective.signal") != name[len("detect "):] {
			t.Fatalf("%s: %v", name, s)
		}
	}
	var events []string
	for _, e := range tracingtest.Named(rec, "detect load")[0].Events() {
		events = append(events, e.Name)
	}
	if strings.Join(events, ", ") != "signal opened, signal closed" {
		t.Errorf("events = %v", events)
	}
}

// TestSplit checks that a signal's query can be rebuilt with one more label to group by, for a breakdown, and only
// when it groups by <by>.
func TestSplit(t *testing.T) {
	latency := config.Signal{
		Name: "span_latency", Detectors: []string{config.DetectorShift}, Levels: &config.Levels{Workload: []string{"service"}},
		PromQL: "histogram_quantile(0.95, sum by (<by>, le) (rate(traces_spanmetrics_latency_bucket[<window>])))",
	}
	logs := config.Signal{Name: "log_volume", LogQL: `sum by (<by>) (rate({job="app"}[<window>]))`, Detectors: []string{config.DetectorDeviation}}
	fixed := config.Signal{Name: "fixed", PromQL: "up", Detectors: []string{config.DetectorDeviation}}
	var src synth
	e := detect.New(settings(), detect.Sources{Metrics: src, Logs: src}, inventory.NewMapping(config.Entities{Preset: "compose"}), []config.Signal{latency, logs, fixed}, nil)
	q, ok := e.Split("span_latency", "http_host")
	if want := "histogram_quantile(0.95, sum by (service, http_host, le) (rate(traces_spanmetrics_latency_bucket[4m])))"; !ok || q != want {
		t.Errorf("Split = %q, %v; want %q", q, ok, want)
	}
	for _, c := range [][2]string{{"span_latency", "service"}, {"log_volume", "level"}, {"fixed", "host"}, {"nope", "host"}} {
		if q, ok := e.Split(c[0], c[1]); ok {
			t.Errorf("Split(%s, %s) = %q, want none", c[0], c[1], q)
		}
	}
}

// TestSignalKey tells occurrences apart by the instant they started, whichever time zone it was read in, as the
// store's JSON and a snapshot read it differently.
func TestSignalKey(t *testing.T) {
	start := time.Date(2026, 11, 13, 12, 40, 0, 0, time.UTC)
	a := detect.Signal{ID: "x", Start: start}
	b := detect.Signal{ID: "x", Start: start.In(time.FixedZone("", 2*3600))}
	c := detect.Signal{ID: "x", Start: start.Add(time.Minute)}
	if a.Key() != b.Key() || a.Key() == c.Key() {
		t.Errorf("keys %s, %s, %s", a.Key(), b.Key(), c.Key())
	}
}

// gated answers a signal's requires check from present, or fails while down; other queries go to synth.
type gated struct {
	synth
	present map[string]bool
	down    bool
}

func (g *gated) Range(ctx context.Context, q string, start, end time.Time, step time.Duration) ([]query.Series, error) {
	metric, ok := strings.CutPrefix(q, "count(")
	if !ok {
		return g.synth.Range(ctx, q, start, end, step)
	}
	switch {
	case g.down:
		return nil, errors.New("connection refused")
	case !g.present[strings.TrimSuffix(metric, ")")]:
		return nil, nil
	}
	return []query.Series{{Points: []query.Point{{T: start, V: 1}}}}, nil
}

// TestRecheck watches a skipped signal once its metric has series, as when the backend was down at the start or the
// metric appears with its first event, and reads its whole history then, so it fires as one watched all along would.
func TestRecheck(t *testing.T) {
	spikeAt := day.Add(14 * time.Hour)
	src := &gated{synth: synth{"load": {{labels: hostA, f: func(t time.Time) (float64, bool) {
		v := daily(t, helsinki)
		if !t.Before(spikeAt) && t.Before(spikeAt.Add(30*time.Minute)) {
			v *= 3
		}
		return v, true
	}}}}, present: map[string]bool{}, down: true}
	load, discards := signal("load", config.DetectorDeviation), signal("discards", config.DetectorHealth)
	load.Requires, discards.Requires = "load_total", "discards_total"
	e := detect.New(settings(), detect.Sources{Metrics: src}, inventory.NewMapping(config.Entities{Preset: "compose"}), []config.Signal{load, discards}, nil)

	skipped := e.Prune(t.Context(), day)
	if len(skipped) != 2 || !skipped[0].Failed || !skipped[1].Failed || len(e.Names()) != 0 {
		t.Fatalf("the backend down: skipped %+v, watching %v", skipped, e.Names())
	}
	src.down, src.present["load_total"] = false, true
	if back := e.Recheck(t.Context(), day.Add(13*time.Hour)); !slices.Equal(back, []string{"load"}) || !slices.Equal(e.Names(), []string{"load"}) {
		t.Fatalf("back up: watched again %v, watching %v", back, e.Names())
	}
	if s := e.Skipped(); len(s) != 1 || s[0].Name != "discards" || s[0].Failed || s[0].Reason != "no discards_total series" {
		t.Errorf("still skipped: %+v", s)
	}
	res := e.Evaluate(t.Context(), day.Add(13*time.Hour), day.Add(15*time.Hour))
	if len(res.Errors) > 0 || len(res.Opened) != 1 || res.Opened[0].Name != "load" {
		t.Errorf("the signal watched again saw the spike: opened %+v, errors %v", res.Opened, res.Errors)
	}
	if back := e.Recheck(t.Context(), day.Add(15*time.Hour)); len(back) != 0 {
		t.Errorf("watched again without series: %v", back)
	}
}

// TestBoots checks which signals say when a host started, and that their query keeps the labels that name a host and
// say what several share, which the detector's own query leaves out.
func TestBoots(t *testing.T) {
	mapping := inventory.NewMapping(config.Entities{Preset: "compose", PartitionLabels: []string{"zone"}})
	signals := append(detect.Catalogue(),
		config.Signal{Name: "switch_boot", PromQL: "max by (<by>) (time() - uptime)", Detectors: []string{config.DetectorRestart}, Restart: config.RestartStartTime, Require: "scope", Levels: &config.Levels{Scope: []string{"device"}}},
		config.Signal{Name: "reboots", PromQL: "max by (<by>) (reboots_total)", Detectors: []string{config.DetectorRestart}, Restart: config.RestartCounter, Require: "scope"},
		config.Signal{Name: "one", PromQL: "max(node_boot_time_seconds)", Detectors: []string{config.DetectorRestart}, Restart: config.RestartStartTime, Require: "scope"})
	var src synth
	got := detect.New(settings(), detect.Sources{Metrics: src}, mapping, signals, nil).Boots()
	if len(got) != 2 {
		t.Fatalf("got %+v, want the catalogue's node_boot and switch_boot: not containers, processes, counters or a query for all hosts", got)
	}
	if q := got[0].Query; !strings.Contains(q, "node_boot_time_seconds") || !strings.Contains(q, "host, ") || !strings.Contains(q, ", zone, node, instance)") {
		t.Errorf("node_boot's query is %q, want it by the entity's labels, zone, node and instance", q)
	}
	if want := (detect.Boots{Query: got[0].Query, Hosts: []string{"host", "node", "instance"}, Shared: []string{"zone", "host"}}); !reflect.DeepEqual(got[0], want) {
		t.Errorf("got %+v, want %+v", got[0], want)
	}
	if want := (detect.Boots{Query: "max by (device, zone, node, instance) (time() - uptime)", Hosts: []string{"device", "node", "instance"}, Shared: []string{"zone", "device"}}); !reflect.DeepEqual(got[1], want) {
		t.Errorf("got %+v, want %+v", got[1], want)
	}
}
