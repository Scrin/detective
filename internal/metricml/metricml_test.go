package metricml

import (
	"context"
	"encoding/binary"
	"hash/fnv"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/query"
)

var t0 = time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)

// noise is a deterministic value in [-1, 1) for key at t.
func noise(key string, t time.Time) float64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key + strconv.FormatInt(t.Unix(), 10)))
	return float64(h.Sum64()%2000)/1000 - 1
}

// daily is a gauge with a daily cycle and noise: 100 ± 20 ± 2.
func daily(key string, t time.Time) float64 {
	day := float64(t.Sub(t0)) / float64(24*time.Hour)
	return 100 + 20*math.Sin(2*math.Pi*day) + 2*noise(key, t)
}

// trimmedConfig is the defaults with the trimmed rule scored too, which the tests compare.
func trimmedConfig() Config {
	c := DefaultConfig()
	c.Trimmed = true
	return c
}

func compose() inventory.Mapping { return inventory.NewMapping(config.Entities{Preset: "compose"}) }

func gauge(host string) map[string]string {
	return map[string]string{"__name__": "queue_depth", "host": host, "job": "app"}
}

// run feeds one series from `from` up to `to` at a minute's step, with value f, checking groups with check at each
// step when it's set.
func run(d *Detector, labels map[string]string, from, to time.Time, f func(time.Time) float64, check func(time.Time)) {
	for t := from; t.Before(to); t = t.Add(time.Minute) {
		d.Ingest([]query.Series{{Labels: labels, Points: []query.Point{{T: t, V: f(t)}}}})
		if check != nil {
			check(t)
		}
	}
}

func TestFeatures(t *testing.T) {
	// Differences 1, 2, 3, … : smoothed over 3 they are 2, 3, 4, …; a vector is the newest and its 5 lags.
	xs := []float64{0, 1, 3, 6, 10, 15, 21, 28, 36}
	vs := features(xs)
	if len(vs) != 1 {
		t.Fatalf("%d vectors from %d values, want 1", len(vs), len(xs))
	}
	if want := (vec{7, 6, 5, 4, 3, 2}); vs[0] != want {
		t.Errorf("vector %v, want %v", vs[0], want)
	}
	if newest(xs) != vs[0] {
		t.Errorf("newest %v, want features' %v", newest(xs), vs[0])
	}
	if len(features(xs[:history-1])) != 0 {
		t.Error("a vector from too few values")
	}
}

func TestTrainSeparates(t *testing.T) {
	var vs []vec
	for i := range 40 {
		var a, b vec
		for j := range dims {
			a[j] = float64(i%3) * 0.01
			b[j] = 10 + float64(i%5)*0.01
		}
		vs = append(vs, a, b)
	}
	c, minDist, maxDist, trimDist := train(vs, 100, 1)
	lo, hi := c[0][0], c[1][0]
	if lo > hi {
		lo, hi = hi, lo
	}
	if math.Abs(lo-0.01) > 0.01 || math.Abs(hi-10.02) > 0.02 || maxDist > 0.1 || minDist > trimDist || trimDist > maxDist {
		t.Errorf("centres %v, distances %v to %v (trimmed %v): want one near 0 and one near 10, all close", c, minDist, maxDist, trimDist)
	}
	if c2, _, _, _ := train(vs, 100, 1); c2 != c {
		t.Error("the same data and seed trained another model")
	}
}

func TestClassify(t *testing.T) {
	types := map[string]string{
		"http_duration_seconds": "histogram", "pg_stat_activity_count": "gauge", "requests": "counter", "container_network_receive_bytes_total": "gauge",
	}
	for _, tc := range []struct {
		name string
		want typing
	}{
		{"node_cpu_seconds_total", typing{kind: KindRate, family: "node_cpu_seconds_total"}},
		{"requests_total", typing{kind: KindRate, family: "requests_total"}},
		{"container_network_receive_bytes_total", typing{kind: KindRate, family: "container_network_receive_bytes_total"}},
		{"http_duration_seconds_sum", typing{kind: KindMean, family: "http_duration_seconds", part: partSum}},
		{"http_duration_seconds_count", typing{kind: KindMean, family: "http_duration_seconds", part: partCount}},
		{"http_duration_seconds_bucket", typing{skip: true}},
		{"pg_stat_activity_count", typing{kind: KindGauge, family: "pg_stat_activity_count"}},
		{"node_boot_time_seconds", typing{kind: KindGauge, family: "node_boot_time_seconds"}},
		{"backup_last_success_timestamp_seconds", typing{kind: KindAge, family: "backup_last_success_timestamp_seconds"}},
		{"process_start_time_seconds", typing{kind: KindGauge, family: "process_start_time_seconds"}},
		{"jobs_created", typing{skip: true}},
		{"up", typing{kind: KindGauge, family: "up"}},
	} {
		if got := classify(tc.name, types); got != tc.want {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestTransform(t *testing.T) {
	rate := &series{kind: KindRate}
	var got []float64
	for i, v := range []float64{0, 60, 180, 30} { // 1/s, 2/s, then a reset to 30
		if x, ok := rate.transform(t0.Add(time.Duration(i)*time.Minute), v, 0, 0); ok {
			got = append(got, x)
		}
	}
	if len(got) != 3 || got[0] != 1 || got[1] != 2 || got[2] != 0.5 {
		t.Errorf("rates %v, want 1 2 0.5", got)
	}
	mean := &series{kind: KindMean}
	got = got[:0]
	for i, p := range [][2]float64{{0, 0}, {3, 10}, {3, 10}, {9, 20}} { // sum, count
		if x, ok := mean.transform(t0.Add(time.Duration(i)*time.Minute), p[0], p[1], 0); ok {
			got = append(got, x)
		}
	}
	if len(got) != 2 || got[0] != 0.3 || got[1] != 0.6 {
		t.Errorf("means %v, want 0.3 then 0.6 (none for the interval with nothing observed)", got)
	}
	age := &series{kind: KindAge}
	for _, c := range []struct {
		name     string
		v, fresh float64
		want     float64
	}{
		{"seconds", float64(t0.Add(-90 * time.Second).Unix()), 60, 90},
		{"milliseconds", float64(t0.Add(-90 * time.Second).UnixMilli()), 60, 90},
		{"fresh", float64(t0.Add(-90 * time.Second).Unix()), 120, 0},
		{"ahead, a clock skewed", float64(t0.Add(3 * time.Second).Unix()), 120, 0},
		{"no epoch time", 0, 120, 0},
		{"no epoch time, unchanged", 5, 120, 5},
	} {
		if x, _ := age.transform(t0, c.v, 0, c.fresh); x != c.want {
			t.Errorf("age %s: %v, want %v", c.name, x, c.want)
		}
	}
}

// TestFreshAgeIgnoresPhase: a clock read at each scrape is aged against the step it's placed on, so its age is the
// scrape's phase within the step; another replica, as after a restart, scrapes at another phase. Without FreshAge the
// older phase is unusual by its level for hours; with it, both read as 0 and nothing is.
func TestFreshAgeIgnoresPhase(t *testing.T) {
	labels := map[string]string{"__name__": "node_time_seconds", "host": "h1", "job": "node"}
	switchAt := t0.Add(60 * time.Hour)
	clock := func(at time.Time) float64 {
		if at.Before(switchAt) {
			return float64(at.Add(-6*time.Second).UnixMilli()) / 1000
		}
		return float64(at.Add(-54*time.Second).UnixMilli()) / 1000
	}
	flagged := func(cfg Config) int {
		d := New(cfg, compose(), nil)
		n := 0
		run(d, labels, t0, switchAt.Add(3*time.Hour), clock, func(at time.Time) {
			if gs := d.Groups(at, RuleNetdata); at.After(switchAt) && len(gs) > 0 && len(gs[0].Anomalous) > 0 {
				n++
			}
		})
		return n
	}
	cfg := DefaultConfig()
	cfg.FreshAge = 0
	if n := flagged(cfg); n == 0 {
		t.Fatal("without FreshAge the older phase is never anomalous: the test doesn't show what FreshAge is for")
	}
	if n := flagged(DefaultConfig()); n > 0 {
		t.Errorf("anomalous at %d steps after the phase moved: want none", n)
	}
}

// TestAgeJudgedOneWay: an age is unusual for being older than its models saw, never younger; and a timestamp not
// refreshed in the models' span isn't judged by its level, as it grows past every range.
func TestAgeJudgedOneWay(t *testing.T) {
	labels := map[string]string{"__name__": "backup_last_success_timestamp_seconds", "host": "h1", "job": "app"}
	anomalous := func(d *Detector, at time.Time) bool {
		gs := d.Groups(at, RuleNetdata)
		return len(gs) > 0 && len(gs[0].Anomalous) > 0
	}

	// Refreshed every half hour, then not at all: anomalous once it's older than its models saw.
	d := New(DefaultConfig(), compose(), nil)
	stop := t0.Add(60 * time.Hour)
	stale := false
	run(d, labels, t0, stop.Add(3*time.Hour), func(at time.Time) float64 {
		if at.After(stop) {
			at = stop
		}
		return float64(at.Truncate(30 * time.Minute).Unix())
	}, func(at time.Time) {
		stale = stale || at.After(stop.Add(2*time.Hour)) && anomalous(d, at)
	})
	if !stale {
		t.Error("a timestamp no longer refreshed isn't anomalous 2 hours on")
	}

	// Last refreshed before the models' span, then refreshed at once, as by a restart: neither its age growing past
	// every range nor the young age after the refresh is unusual. The moment of the refresh may be, by its shape.
	d = New(DefaultConfig(), compose(), nil)
	static, refresh := t0.Add(-10*24*time.Hour), t0.Add(60*time.Hour)
	var flagged []string
	run(d, labels, t0, refresh.Add(6*time.Hour), func(at time.Time) float64 {
		if at.Before(refresh) {
			return float64(static.Unix())
		}
		return float64(refresh.Unix())
	}, func(at time.Time) {
		quiet := at.After(t0.Add(50*time.Hour)) && at.Before(refresh) || at.After(refresh.Add(30*time.Minute))
		if quiet && anomalous(d, at) {
			flagged = append(flagged, at.Sub(refresh).String())
		}
	})
	if len(flagged) > 0 {
		t.Errorf("anomalous at %d steps, the first %s after the refresh: want none", len(flagged), flagged[0])
	}
}

func TestPairs(t *testing.T) {
	d := New(trimmedConfig(), compose(), nil)
	pt := []query.Point{{T: t0, V: 1}}
	d.Ingest([]query.Series{
		{Labels: map[string]string{"__name__": "lat_sum", "host": "h1"}, Points: pt},
		{Labels: map[string]string{"__name__": "lat_count", "host": "h1"}, Points: pt},
		{Labels: map[string]string{"__name__": "jobs_count", "host": "h1"}, Points: pt},
		{Labels: map[string]string{"__name__": "lat_bucket", "host": "h1", "le": "1"}, Points: pt},
	})
	got := map[string]string{}
	for _, s := range d.Series() {
		got[s.Family] = s.Kind
	}
	if len(got) != 2 || got["lat"] != "mean" || got["jobs_count"] != "rate" {
		t.Errorf("series %v: want lat as a mean and the unpaired jobs_count as a rate", got)
	}
	if d.Totals().Skipped != 1 {
		t.Errorf("skipped %d, want the bucket", d.Totals().Skipped)
	}
}

// TestCalmThenSpike: three calm days of a daily cycle fill the ring with few bits; then a spike makes the series
// anomalous within minutes, and it's calm again a few minutes after.
func TestCalmThenSpike(t *testing.T) {
	d := New(trimmedConfig(), compose(), nil)
	labels := gauge("h1")
	d.CountFrom(t0.Add(48 * time.Hour))
	end := t0.Add(72 * time.Hour)
	run(d, labels, t0, end, func(t time.Time) float64 { return daily("h1", t) }, nil)
	s := d.Series()[0]
	if s.Models != d.cfg.Models {
		t.Errorf("%d models after three days, want a full ring of %d", s.Models, d.cfg.Models)
	}
	if rate := float64(s.KMeans+s.Level) / float64(s.Scored); s.Scored < 1400 || rate > 0.01 {
		t.Errorf("calm day: %d scored, bit rate %.3f, want well under 1%%", s.Scored, rate)
	}
	if s.Anomalous > 10 {
		t.Errorf("calm day: anomalous for %d samples", s.Anomalous)
	}

	var anomalousAt, calmAt time.Time
	spike := end.Add(10 * time.Minute)
	run(d, labels, end, end.Add(time.Hour), func(t time.Time) float64 {
		if !t.Before(spike) && t.Before(spike.Add(3*time.Minute)) {
			return daily("h1", t) + 60
		}
		return daily("h1", t)
	}, func(t time.Time) {
		gs := d.Groups(t, RuleNetdata)
		switch anomalous := len(gs) == 1 && len(gs[0].Anomalous) == 1; {
		case anomalous && anomalousAt.IsZero():
			anomalousAt = t
		case !anomalous && !anomalousAt.IsZero() && calmAt.IsZero():
			calmAt = t
		}
	})
	if anomalousAt.Before(spike) || anomalousAt.After(spike.Add(5*time.Minute)) {
		t.Errorf("anomalous at %v, want within minutes of the spike at %v", anomalousAt, spike)
	}
	if calmAt.IsZero() || calmAt.After(spike.Add(20*time.Minute)) {
		t.Errorf("calm again at %v, want within minutes after the spike", calmAt)
	}
}

// TestLevelShift: a value that steps far outside its usual range and stays there is anomalous by its level long
// after the k-means bit has stopped seeing the step, because training leaves the anomalous span out; after a day
// the new level is learned (absorbed) and the series is calm.
func TestLevelShift(t *testing.T) {
	d := New(trimmedConfig(), compose(), nil)
	labels := gauge("h1")
	shift := t0.Add(72 * time.Hour)
	run(d, labels, t0, shift, func(t time.Time) float64 { return daily("h1", t) }, nil)
	at := map[time.Duration]Group{}
	run(d, labels, shift, shift.Add(32*time.Hour), func(t time.Time) float64 { return daily("h1", t) + 200 }, func(t time.Time) {
		if since := t.Sub(shift); since%time.Hour == 0 {
			at[since] = d.Groups(t, RuleNetdata)[0]
		}
	})
	for _, h := range []time.Duration{1, 6, 12, 20} {
		g := at[h*time.Hour]
		if len(g.Anomalous) != 1 || !g.Anomalous[0].Level {
			t.Errorf("%d h after the shift: %+v, want anomalous by its level", h, g.Anomalous)
		}
	}
	if g := at[31*time.Hour]; len(g.Anomalous) != 0 {
		t.Errorf("31 h after the shift: still anomalous %+v, want the new level absorbed", g.Anomalous)
	}
	if d.Totals().Absorbed != 1 {
		t.Errorf("absorbed %d, want 1", d.Totals().Absorbed)
	}
}

// TestFlatModelVotes: a series whose older model learned growth and whose newer ones learned a constant isn't called
// unusual for staying constant: the flat models vote normal for it, though they abstain for anything else.
func TestFlatModelVotes(t *testing.T) {
	cfg := trimmedConfig()
	growth := Model{Centres: [2]vec32{{5, 5, 5, 5, 5, 5}, {6, 6, 6, 6, 6, 6}}, MinDist: 0, MaxDist: 1, Lo: 0, Hi: 1e6, trim: &trimmed{dist: 0.8}}
	flat := Model{Lo: 0, Hi: 0}
	s := &series{models: []Model{growth, flat}}
	var zero vec
	if nd, trim := s.judge(&cfg, 0, zero, levelBoth); nd.kmeans || trim.kmeans {
		t.Errorf("constant after growth: k-means bits %v / %v, want none: the flat model votes normal", nd.kmeans, trim.kmeans)
	}
	jump := vec{9, 9, 9, 9, 9, 9}
	if nd, _ := s.judge(&cfg, 0, jump, levelBoth); !nd.kmeans {
		t.Error("a jump the growth model finds unusual: no k-means bit, want one: the flat model abstains")
	}
}

// TestCounterAsGauge: a counter its exporter types as a gauge rises out of every range it's trained on; once its
// first window shows it only rises, apart from a reset, its rate is modelled, which is calm.
func TestCounterAsGauge(t *testing.T) {
	d := New(trimmedConfig(), compose(), map[string]string{"cache_hits": "gauge"})
	labels := map[string]string{"__name__": "cache_hits", "host": "h1", "job": "app"}
	d.CountFrom(t0.Add(48 * time.Hour))
	var total float64
	run(d, labels, t0, t0.Add(72*time.Hour), func(at time.Time) float64 {
		if at.Equal(t0.Add(20 * time.Minute)) {
			total = 0 // a restart
		}
		total += 100 + 20*noise("hits", at)
		return total
	}, nil)
	s := d.Series()[0]
	if s.Kind != "rate" || !s.Retyped || d.Totals().Retyped != 1 {
		t.Fatalf("kind %s, retyped %v; want a rate", s.Kind, s.Retyped)
	}
	if s.Anomalous > 10 || s.Level > 10 {
		t.Errorf("a calm counter's rate: %d level bits and %d anomalous samples on its third day, want almost none", s.Level, s.Anomalous)
	}
}

// TestRetyping: a counter typed as a gauge that's idle when first watched is retyped once it counts, at a later
// training; a gauge that only rose while first watched, such as a cache filling, is retyped, then reverted for good
// when it falls as gauges do; a negative gauge that only rises isn't retyped.
func TestRetyping(t *testing.T) {
	cases := []struct {
		name              string
		f                 func(at time.Time) float64
		kind              string
		retyped, reverted bool
	}{
		{"idle counter", func(at time.Time) float64 {
			if m := at.Sub(t0).Minutes(); m >= 120 {
				return 50 * (m - 120)
			}
			return 0
		}, "rate", true, false},
		{"cache filling, then evicting", func(at time.Time) float64 {
			m := at.Sub(t0).Minutes()
			switch {
			case m < 90:
				return 10 * m
			case m < 300:
				return 900 - 0.5*(m-90) // evictions: falls of a few percent
			}
			return 795 + 20*noise("cache", at)
		}, "gauge", true, true},
		{"rising below zero", func(at time.Time) float64 { return -1000 + at.Sub(t0).Minutes() }, "gauge", false, false},
		{"counter restarting with a burst", func(at time.Time) float64 {
			if m := at.Sub(t0).Minutes(); m >= 300 {
				return 5000 + 100*(m-300) // its first value after the restart counts the burst since: 15% of before
			}
			return 100 * at.Sub(t0).Minutes()
		}, "rate", true, false},
	}
	for _, tc := range cases {
		d := New(trimmedConfig(), compose(), map[string]string{"x": "gauge"})
		run(d, map[string]string{"__name__": "x", "host": "h1", "job": "app"}, t0, t0.Add(12*time.Hour), tc.f, nil)
		s := d.Series()[0]
		if s.Kind != tc.kind || s.Retyped != tc.retyped || s.Reverted != tc.reverted {
			t.Errorf("%s: kind %s, retyped %v, reverted %v; want %s, %v, %v", tc.name, s.Kind, s.Retyped, s.Reverted, tc.kind, tc.retyped, tc.reverted)
		}
	}
}

// TestShardsAgree: a replay gives the same report with one worker as with several, so sharding the series changes
// how fast it is and nothing else.
func TestShardsAgree(t *testing.T) {
	fault := t0.Add(60 * time.Hour)
	reports := make([]*ReplayReport, 0, 2)
	for _, workers := range []int{1, 5} {
		cfg := trimmedConfig()
		cfg.Workers = workers
		rep, err := Replay(t.Context(), manyHosts{fault: fault}, ReplayOptions{
			Selectors: []string{`{job="app"}`}, From: t0, To: t0.Add(66 * time.Hour), Step: time.Minute, Chunk: 3 * time.Hour,
			Warmup: 48 * time.Hour, Config: cfg, Rollups: []RollupConfig{DefaultRollup()}, Mapping: compose(),
		})
		if err != nil {
			t.Fatal(err)
		}
		reports = append(reports, rep)
	}
	one, many := reports[0], reports[1]
	if len(one.Signals[0]) == 0 || one.Totals.Series != 12 {
		t.Fatalf("one worker: %d series, signals %+v; want 12 series and the fault's signal", one.Totals.Series, one.Signals[0])
	}
	if !reflect.DeepEqual(one.Totals, many.Totals) || !reflect.DeepEqual(one.Series, many.Series) ||
		!reflect.DeepEqual(one.Signals, many.Signals) || !reflect.DeepEqual(one.TrimmedSignals, many.TrimmedSignals) {
		t.Errorf("one worker and five disagree:\n%+v\n%+v\n%+v\n%+v", one.Totals, many.Totals, one.Signals, many.Signals)
	}
}

// manyHosts serves six hosts' queue depths and request counters, the first host's queue with a fault from fault for
// an hour.
type manyHosts struct{ fault time.Time }

func (w manyHosts) Range(_ context.Context, _ string, start, end time.Time, step time.Duration) ([]query.Series, error) {
	var out []query.Series
	for h := range 6 {
		host := "h" + strconv.Itoa(h)
		for _, name := range []string{"queue_depth", "requests_total"} {
			s := query.Series{Labels: map[string]string{"__name__": name, "host": host, "job": "app"}}
			for t := start; !t.After(end); t = t.Add(step) {
				v := daily(host+name, t)
				if name == "requests_total" {
					v = 10 * float64(t.Sub(t0)/time.Minute)
				}
				if h == 0 && name == "queue_depth" && !t.Before(w.fault) && t.Before(w.fault.Add(time.Hour)) {
					v += 150
				}
				s.Points = append(s.Points, query.Point{T: t, V: v})
			}
			out = append(out, s)
		}
	}
	return out, nil
}

// TestTrimmedRule: a spike in a new series' first hour is learned by its first two models, so for as long as they're
// in the ring Netdata's rule can't call a later, smaller fault unusual: their bar is the spike. The trimmed rule
// leaves the spike out, at a minute's step too, and sees the fault. Without the spike both see it.
func TestTrimmedRule(t *testing.T) {
	spike, fault := t0.Add(10*time.Minute), t0.Add(30*time.Hour)
	// seen reports whether each rule found the series anomalous within 5 minutes of the fault, and the first model.
	seen := func(withSpike bool) (nd, trim bool, first Model) {
		d := New(trimmedConfig(), compose(), nil)
		labels := gauge("h1")
		run(d, labels, t0, fault.Add(5*time.Minute), func(at time.Time) float64 {
			v := daily("h1", at)
			switch {
			case withSpike && at.Equal(spike):
				v += 500
			case !at.Before(fault) && at.Before(fault.Add(2*time.Minute)):
				v += 40
			}
			return v
		}, func(at time.Time) {
			if !at.Before(fault) {
				nd = nd || len(d.Groups(at, RuleNetdata)[0].Anomalous) > 0
				trim = trim || len(d.Groups(at, RuleTrimmed)[0].Anomalous) > 0
			}
		})
		return nd, trim, d.series[labelKey(labels, "queue_depth")].models[0]
	}
	if nd, trim, _ := seen(false); !nd || !trim {
		t.Fatalf("without the spike: anomalous under Netdata's rule %v, the trimmed rule %v; want both", nd, trim)
	}
	nd, trim, first := seen(true)
	if !first.From().Equal(t0) || first.trim == nil || first.MaxDist < 10*first.trim.dist || first.trim.hi > 200 || first.Hi < 500 {
		t.Fatalf("the first model %+v: want the spike in its window, setting its farthest distance and highest value but not its trimmed ones", first)
	}
	if nd {
		t.Error("anomalous under Netdata's rule: want the fault hidden by the models that learned the spike")
	}
	if !trim {
		t.Error("not anomalous under the trimmed rule within 5 minutes of the fault")
	}
	if trimDistance([]float64{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}) != 2 {
		t.Error("trimDistance: want the farthest left after leaving out 9")
	}
	if lo, hi := trimRange([]float64{-50, 1, 2, 3, 500}); lo != 1 || hi != 3 {
		t.Errorf("trimRange: %v to %v, want 1 to 3", lo, hi)
	}
}

func TestRollup(t *testing.T) {
	r := NewRollup(DefaultRollup())
	ent := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "h1"}, Group: inventory.Ref{Label: "job", Value: "app"}}
	bad := func(n int, since time.Time, ratio float64) []SeriesView {
		var vs []SeriesView
		for i := range n {
			vs = append(vs, SeriesView{Key: strconv.Itoa(i), Labels: gauge("h1"), Ratio: ratio, Since: since, KMeans: true, Established: 48 * time.Hour})
		}
		return vs
	}
	opened, _ := r.Step(t0, []Group{{Entity: ent, Family: "queue_depth", Scored: 10, Anomalous: bad(2, t0, 2)}})
	if len(opened) != 0 {
		t.Fatalf("2 of 10 under a share of 0.3 opened %v", opened)
	}
	opened, _ = r.Step(t0.Add(time.Minute), []Group{{Entity: ent, Family: "queue_depth", Scored: 10, Anomalous: bad(4, t0, 2)}})
	if len(opened) != 1 || !opened[0].Start.Equal(t0) || opened[0].Detector != DetectorName || !strings.Contains(opened[0].Summary, "4 of 10") {
		t.Fatalf("4 of 10: %+v", opened)
	}
	var closed [][]detect.Signal
	for m := 2; m <= 12; m++ {
		_, c := r.Step(t0.Add(time.Duration(m)*time.Minute), []Group{{Entity: ent, Family: "queue_depth", Scored: 10}})
		closed = append(closed, c)
	}
	ended := 0
	for i, c := range closed {
		if len(c) == 1 {
			ended++
			if !c[0].End.Equal(t0.Add(time.Minute)) || i != 9 {
				t.Errorf("closed at step %d with end %v, want 10 minutes after the last anomalous minute", i+2, c[0].End)
			}
		}
	}
	if ended != 1 {
		t.Errorf("closed %d times", ended)
	}

	// One series of a hundred, long and far beyond its models, opens a signal on its own.
	since := t0.Add(-15 * time.Minute)
	opened, _ = r.Step(t0, []Group{{Entity: ent, Family: "big", Scored: 100, Anomalous: bad(1, since, 5)}})
	if len(opened) != 1 || !strings.Contains(opened[0].Summary, "one series of big") {
		t.Errorf("a lone sustained series: %+v", opened)
	}

	// A signal closes once its family stops meeting the conditions, though one series stays anomalous: 1 of 10, just
	// anomalous, is neither a share nor a lone series long and far enough.
	r = NewRollup(DefaultRollup())
	r.Step(t0, []Group{{Entity: ent, Family: "queue_depth", Scored: 10, Anomalous: bad(4, t0, 2)}})
	closedAt := -1
	for m := 1; m <= 15; m++ {
		at := t0.Add(time.Duration(m) * time.Minute)
		if _, c := r.Step(at, []Group{{Entity: ent, Family: "queue_depth", Scored: 10, Anomalous: bad(1, at, 2)}}); len(c) == 1 {
			closedAt = m
		}
	}
	if closedAt != 10 {
		t.Errorf("closed at minute %d, want 10: 10 minutes after the family last met its conditions", closedAt)
	}

	// The only series of a family, just anomalous, is all of it, but one series must meet a lone series' conditions.
	opened, _ = r.Step(t0, []Group{{Entity: ent, Family: "single", Scored: 1, Anomalous: bad(1, t0, 5)}})
	if len(opened) != 0 {
		t.Errorf("1 of 1, anomalous for a minute, opened %+v", opened)
	}

	// With Hold, a family must keep meeting its conditions that long; a flap starts the wait again.
	held := DefaultRollup()
	held.Hold = 5 * time.Minute
	r = NewRollup(held)
	at := func(m int, n int) []detect.Signal {
		var g []Group
		if n > 0 {
			g = []Group{{Entity: ent, Family: "queue_depth", Scored: 4, Anomalous: bad(n, t0, 2)}}
		}
		o, _ := r.Step(t0.Add(time.Duration(m)*time.Minute), g)
		return o
	}
	opens := -1
	for m, n := range []int{2, 2, 2, 0, 2, 2, 2, 2, 2, 2, 2} {
		if o := at(m, n); len(o) > 0 {
			opens = m
			if !o[0].Start.Equal(t0) {
				t.Errorf("held: starts %v, want when its series became anomalous", o[0].Start)
			}
		}
	}
	if opens != 9 {
		t.Errorf("held: opened at minute %d, want 9: 5 minutes after it met its conditions again at 4", opens)
	}
}

// world serves two hosts' queue depths, the first with a fault from fault for two hours.
type world struct{ fault time.Time }

func (w world) Range(_ context.Context, q string, start, end time.Time, step time.Duration) ([]query.Series, error) {
	if q != `{job="app"}` {
		return nil, nil
	}
	var out []query.Series
	for _, h := range []string{"h1", "h2"} {
		s := query.Series{Labels: gauge(h)}
		for t := start; !t.After(end); t = t.Add(step) {
			v := daily(h, t)
			if h == "h1" && !t.Before(w.fault) && t.Before(w.fault.Add(2*time.Hour)) {
				v += 150
			}
			s.Points = append(s.Points, query.Point{T: t, V: v})
		}
		out = append(out, s)
	}
	return out, nil
}

// TestReplay replays three and a half days with a fault on h1 on the fourth: the signal is on h1, starts at the
// fault, ends after it, and matches an event there; the calm h2 raises none.
func TestReplay(t *testing.T) {
	fault := t0.Add(78 * time.Hour)
	tight := DefaultRollup()
	tight.Share = 0.6
	rep, err := Replay(t.Context(), world{fault: fault}, ReplayOptions{
		Selectors: []string{`{job="app"}`}, From: t0, To: t0.Add(84 * time.Hour), Step: time.Minute, Chunk: 2 * time.Hour,
		Warmup: 48 * time.Hour, Config: trimmedConfig(), Rollups: []RollupConfig{DefaultRollup(), tight}, Mapping: compose(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Totals.Series != 2 || len(rep.Signals) != 2 || len(rep.TrimmedSignals) != 2 {
		t.Fatalf("totals %+v, %d and %d signal lists", rep.Totals, len(rep.Signals), len(rep.TrimmedSignals))
	}
	for rule, sigs := range map[string][]detect.Signal{"netdata": rep.Signals[0], "trimmed": rep.TrimmedSignals[0]} {
		if len(sigs) == 0 || sigs[0].Entity.Scope.Value != "h1" || sigs[0].Start.Before(fault) || sigs[0].Start.After(fault.Add(5*time.Minute)) {
			t.Fatalf("%s: signals %+v: want the first on h1 from the fault", rule, sigs)
		}
	}
	sigs := rep.Signals[0]
	if len(sigs) != 1 || sigs[0].End.Before(fault.Add(2*time.Hour)) {
		t.Fatalf("signals %+v: want one on h1 from the fault to after its end", sigs)
	}
	var trim SeriesStats
	for _, s := range rep.Series {
		trim.TrimmedKMeans += s.TrimmedKMeans
		trim.TrimmedAnomalous += s.TrimmedAnomalous
	}
	if trim.TrimmedKMeans == 0 || trim.TrimmedAnomalous == 0 {
		t.Errorf("trimmed rule stats %+v: want bits and anomalous samples counted", trim)
	}
	ms := MatchEvents([]Event{{At: fault.Add(time.Minute), Scope: "h1", Kind: "alert", Name: "QueueHigh"}, {At: fault, Scope: "h2"}}, sigs, 30*time.Minute)
	if len(ms) != 2 || len(ms[0].Signals)+len(ms[1].Signals) != 1 {
		t.Errorf("matches %+v: want the h1 event matched, the h2 one not", ms)
	}
}

// TestYoungRingTrainsOnEverything: a series with fewer than MaskFrom models trains on its whole window though its
// models found all of it anomalous, as that's mostly what they haven't seen yet; with MaskFrom models it leaves those
// spans out, and keeps its old models when they're most of the window.
func TestYoungRingTrainsOnEverything(t *testing.T) {
	d := New(DefaultConfig(), compose(), nil)
	ls := gauge("h1")
	var pts []query.Point
	for m := range 7 * 60 {
		at := t0.Add(time.Duration(m) * time.Minute)
		pts = append(pts, query.Point{T: at, V: daily("h1", at)})
	}
	d.Ingest([]query.Series{{Labels: ls, Points: pts}})
	s := d.series[labelKey(ls, "queue_depth")]
	if len(s.models) == 0 {
		t.Fatal("no model from 7 hours")
	}
	at := t0.Add(7 * time.Hour)
	anomalousAll := func() {
		s.state = hysteresis{anomalous: true, since: instantOf(t0)}
		s.nextTry, s.keptOld = 0, 0
	}

	s.models = s.models[:1]
	anomalousAll()
	s.train(d, at)
	if len(s.models) != 2 || s.keptOld != 0 {
		t.Errorf("one model, its window all anomalous: %d models, kept old %d; want a second trained on it all", len(s.models), s.keptOld)
	}
	for len(s.models) < d.cfg.MaskFrom {
		s.models = append(s.models, s.models[0])
	}
	anomalousAll()
	s.train(d, at)
	if len(s.models) != d.cfg.MaskFrom || s.keptOld != 1 {
		t.Errorf("%d models, its window all anomalous: %d models, kept old %d; want the old ones kept", d.cfg.MaskFrom, len(s.models), s.keptOld)
	}
}

// TestTiers: a family that meets the join conditions opens a join-only signal; once it also meets the open
// conditions for their hold, the signal is sent again, promoted; past the daily cap, others stay join-only.
func TestTiers(t *testing.T) {
	ent := func(h string) inventory.Entity {
		return inventory.Entity{Scope: inventory.Ref{Label: "host", Value: h}, Group: inventory.Ref{Label: "job", Value: "app"}}
	}
	bad := func(h string, n int) Group {
		var vs []SeriesView
		for i := range n {
			vs = append(vs, SeriesView{Key: h + strconv.Itoa(i), Labels: gauge(h), Ratio: 2, Since: t0, KMeans: true, Established: 48 * time.Hour})
		}
		return Group{Entity: ent(h), Family: "queue_depth", Scored: 4, Anomalous: vs}
	}
	open := DefaultRollup()
	open.Share, open.MinAnomalous, open.Hold = 0.5, 3, 5*time.Minute
	ts := NewTiers(DefaultRollup(), open, 1)
	var sent []detect.Signal
	var held []Hold
	for m := range 12 {
		groups := []Group{bad("h1", 2), bad("h2", 2)}
		if m >= 3 {
			groups = []Group{bad("h1", 3), bad("h2", 3)} // both meet the open conditions from minute 3
		}
		o, _, h := ts.Step(t0.Add(time.Duration(m)*time.Minute), groups)
		sent, held = append(sent, o...), append(held, h...)
	}
	var joinOnly, promoted []string
	for _, s := range sent {
		if s.JoinOnly {
			joinOnly = append(joinOnly, s.Entity.Scope.Value)
		} else {
			promoted = append(promoted, s.Entity.Scope.Value)
		}
	}
	if len(joinOnly) != 2 || len(promoted) != 1 || promoted[0] != "h1" {
		t.Errorf("sent join-only on %v and promoted on %v; want join-only on both hosts, and one promoted within the cap of 1", joinOnly, promoted)
	}
	if st := ts.Stats(); st.Opened != 2 || st.Promoted != 1 || st.Capped != 1 || st.Open != 2 || st.OpenPromoted != 1 {
		t.Errorf("stats %+v", st)
	}
	// The one the cap held back is reported once, for the log.
	if len(held) != 1 || held[0].Reason != HoldCapped || held[0].Signal.Entity.Scope.Value != "h2" {
		t.Errorf("held %+v; want h2's, capped, once", held)
	}
}

// TestTiersHabitual: a family whose signals came on its entity on 4 of the 7 days before is habitual there: its
// signal opens join-only, saying so, and isn't promoted though it meets the open conditions, nor counted against the
// cap; another entity's first anomaly still is promoted; and a restart carries the days over.
func TestTiersHabitual(t *testing.T) {
	ent := func(h string) inventory.Entity {
		return inventory.Entity{Scope: inventory.Ref{Label: "host", Value: h}, Group: inventory.Ref{Label: "job", Value: "app"}}
	}
	bad := func(h string) Group {
		var vs []SeriesView
		for i := range 3 {
			vs = append(vs, SeriesView{Key: h + strconv.Itoa(i), Labels: gauge(h), Ratio: 2, Since: t0, KMeans: true, Established: 48 * time.Hour})
		}
		return Group{Entity: ent(h), Family: "queue_depth", Scored: 4, Anomalous: vs}
	}
	open := DefaultRollup()
	open.Share, open.MinAnomalous, open.Hold = 0.5, 3, 5*time.Minute
	ts := NewTiers(DefaultRollup(), open, 10).Habitual(4)
	// day runs a 12-minute anomaly on the hosts at noon of day d, then lets the signals close, and returns what was sent
	// and what was held back.
	var held []Hold
	day := func(ts *Tiers, d int, hosts ...string) []detect.Signal {
		noon := t0.Add(time.Duration(d)*24*time.Hour + 12*time.Hour)
		var sent []detect.Signal
		held = nil
		for m := range 12 {
			var groups []Group
			for _, h := range hosts {
				groups = append(groups, bad(h))
			}
			o, _, h := ts.Step(noon.Add(time.Duration(m)*time.Minute), groups)
			sent, held = append(sent, o...), append(held, h...)
		}
		ts.Step(noon.Add(3*time.Hour), nil)
		return sent
	}
	promotedOn := func(sent []detect.Signal, h string) (promoted bool, habitual int) {
		for _, s := range sent {
			if s.Entity.Scope.Value == h {
				promoted = promoted || !s.JoinOnly
				habitual = max(habitual, s.HabitualDays)
			}
		}
		return promoted, habitual
	}
	for d := range 4 {
		if p, _ := promotedOn(day(ts, d, "h1"), "h1"); !p {
			t.Fatalf("day %d: h1 not promoted, with %d days before it", d, d)
		}
	}
	sent := day(ts, 4, "h1", "h2")
	if p, n := promotedOn(sent, "h1"); p || n != 4 {
		t.Errorf("day 4: h1 promoted %v, habitual days %d; want held back, habitual on 4 days", p, n)
	}
	if p, _ := promotedOn(sent, "h2"); !p {
		t.Error("day 4: h2's first anomaly not promoted")
	}
	if len(held) != 1 || held[0].Reason != HoldHabitual || held[0].Signal.Entity.Scope.Value != "h1" || held[0].Signal.HabitualDays != 4 {
		t.Errorf("day 4: held %+v; want h1's, habitual on 4 days, once", held)
	}
	if st := ts.Stats(); st.Promoted != 5 || st.Habitual != 1 || st.HabitualFamilies != 1 {
		t.Errorf("stats %+v: want 5 promotions (h1 four days, h2 once), 1 held back, h1 habitual", st)
	}

	// A restart carries the days over: h1 stays habitual on day 5.
	after := NewTiers(DefaultRollup(), open, 10).Habitual(4)
	after.Restore(ts.State(), t0.Add(5*24*time.Hour))
	if p, n := promotedOn(day(after, 5, "h1"), "h1"); p || n != 5 {
		t.Errorf("after a restart, day 5: h1 promoted %v, habitual days %d; want held back, habitual on 5 days", p, n)
	}
	// Off by default: the same history promotes.
	off := NewTiers(DefaultRollup(), open, 10)
	off.Restore(ts.State(), t0.Add(5*24*time.Hour))
	if p, _ := promotedOn(day(off, 5, "h1"), "h1"); !p {
		t.Error("with the rule off, h1 isn't promoted")
	}
}

// TestTiersHeldBack: a family that only joins isn't promoted, nor is a signal that began just after a change on its
// entity; a change longer before still lets it be. Each is reported once, with the change it followed, and neither
// counts against the cap. A restart keeps them held back without reporting them again.
func TestTiersHeldBack(t *testing.T) {
	ent := func(h string) inventory.Entity {
		return inventory.Entity{Scope: inventory.Ref{Label: "host", Value: h}, Group: inventory.Ref{Label: "job", Value: "app"}}
	}
	bad := func(h, family string) Group {
		var vs []SeriesView
		for i := range 3 {
			vs = append(vs, SeriesView{Key: h + strconv.Itoa(i), Labels: gauge(h), Ratio: 2, Since: t0, KMeans: true, Established: 48 * time.Hour})
		}
		return Group{Entity: ent(h), Family: family, Scored: 4, Anomalous: vs}
	}
	changes := map[string]detect.Change{
		"h2": {At: t0.Add(-10 * time.Minute), Kind: detect.ChangeRestart, Name: "start", Entity: ent("h2")},
		"h3": {At: t0.Add(-30 * time.Minute), Kind: detect.ChangeRestart, Name: "start", Entity: ent("h3")},
	}
	var asked [][2]time.Time
	find := func(e inventory.Entity, from, to time.Time) (detect.Change, bool) {
		asked = append(asked, [2]time.Time{from, to})
		ch, ok := changes[e.Scope.Value]
		return ch, ok && !ch.At.Before(from) && !ch.At.After(to)
	}
	joinOnly, err := FamilyMatcher([]string{"go_gc_.*", "go_memstats_.*"})
	if err != nil {
		t.Fatal(err)
	}
	open := DefaultRollup()
	open.Share, open.MinAnomalous, open.Hold = 0.5, 3, 5*time.Minute
	groups := []Group{bad("h1", "go_gc_duration_seconds"), bad("h2", "queue_depth"), bad("h3", "queue_depth")}
	steps := func(ts *Tiers, from time.Time) (sent []detect.Signal, held []Hold) {
		for m := range 12 {
			o, _, h := ts.Step(from.Add(time.Duration(m)*time.Minute), groups)
			sent, held = append(sent, o...), append(held, h...)
		}
		return sent, held
	}
	promoted := func(sent []detect.Signal) map[string]bool {
		out := map[string]bool{}
		for _, s := range sent {
			out[s.Entity.Scope.Value] = out[s.Entity.Scope.Value] || !s.JoinOnly
		}
		return out
	}

	ts := NewTiers(DefaultRollup(), open, 1).JoinOnly(joinOnly).AfterChange(find)
	sent, held := steps(ts, t0)
	if p := promoted(sent); p["h1"] || p["h2"] || !p["h3"] {
		t.Errorf("promoted %v; want only h3, whose change came 30 minutes before", p)
	}
	why := map[string]Hold{}
	for _, h := range held {
		why[h.Signal.Entity.Scope.Value] = h
	}
	if len(held) != 2 || why["h1"].Reason != HoldJoinOnly || why["h2"].Reason != HoldChange || !why["h2"].Change.At.Equal(changes["h2"].At) {
		t.Errorf("held %+v; want h1's as join_only and h2's after its restart, each once", held)
	}
	if want := [2]time.Time{t0.Add(-ChangeLead), t0.Add(ChangeSlack)}; len(asked) == 0 || asked[0] != want {
		t.Errorf("asked for changes in %v; want from %s before the signal's start to %s after", asked, ChangeLead, ChangeSlack)
	}
	if st := ts.Stats(); st.JoinOnly != 1 || st.Changed != 1 || st.Promoted != 1 || st.Capped != 0 {
		t.Errorf("stats %+v: want one held back of each, h3 promoted within the cap of 1", st)
	}
	state := ts.State()
	if state.Held["metricml/go_gc_duration_seconds/host=h1/job=app"] != HoldJoinOnly || state.Held["metricml/queue_depth/host=h2/job=app"] != HoldChange || len(state.Habitual) != 0 {
		t.Fatalf("state %+v: want h1 and h2 held, with why", state)
	}

	// After a restart, with no changes recorded any more: h2 stays held back, unreported.
	clear(changes)
	after := NewTiers(DefaultRollup(), open, 10).JoinOnly(joinOnly).AfterChange(find)
	after.Restore(state, t0.Add(20*time.Minute))
	sent, held = steps(after, t0.Add(20*time.Minute))
	if p := promoted(sent); p["h1"] || p["h2"] || !p["h3"] || len(held) > 0 {
		t.Errorf("after a restart, promoted %v and held %+v; want h1 and h2 still held back, unreported", p, held)
	}
}

func TestFamilyMatcher(t *testing.T) {
	match, err := FamilyMatcher([]string{"go_gc_.*", "go_memstats_.*", "go_sched_.*"})
	if err != nil {
		t.Fatal(err)
	}
	for family, want := range map[string]bool{
		"go_gc_duration_seconds": true, "go_memstats_alloc_bytes_total": true, "go_sched_latencies_seconds": true,
		"go_goroutines": false, "go_threads": false, "process_resident_memory_bytes": false, "my_go_gc_duration_seconds": false,
	} {
		if match(family) != want {
			t.Errorf("%s: matched %v, want %v", family, !want, want)
		}
	}
	if m, err := FamilyMatcher(nil); m != nil || err != nil {
		t.Errorf("no patterns: %v, %v; want no matcher", m != nil, err)
	}
	if _, err := FamilyMatcher([]string{"go_(gc"}); err == nil {
		t.Error("a pattern that isn't a regular expression: no error")
	}
}

// TestTiersRestore: tiers restored from an earlier run's state carry on with its cap. The signal it promoted opens
// again sent as promoted, without counting again; the one its cap held back stays join-only though the cap has room
// now; the day's promotion still counts against the cap; a restored signal that doesn't open again within the grace
// is forgotten.
func TestTiersRestore(t *testing.T) {
	ent := func(h string) inventory.Entity {
		return inventory.Entity{Scope: inventory.Ref{Label: "host", Value: h}, Group: inventory.Ref{Label: "job", Value: "app"}}
	}
	bad := func(h string, n int) Group {
		var vs []SeriesView
		for i := range n {
			vs = append(vs, SeriesView{Key: h + strconv.Itoa(i), Labels: gauge(h), Ratio: 2, Since: t0, KMeans: true, Established: 48 * time.Hour})
		}
		return Group{Entity: ent(h), Family: "queue_depth", Scored: 4, Anomalous: vs}
	}
	open := DefaultRollup()
	open.Share, open.MinAnomalous, open.Hold = 0.5, 3, 5*time.Minute
	before := NewTiers(DefaultRollup(), open, 1)
	for m := range 12 {
		before.Step(t0.Add(time.Duration(m)*time.Minute), []Group{bad("h1", 3), bad("h2", 3)})
	}
	state := before.State()
	if len(state.Promotions) != 1 || len(state.Promoted) != 1 || len(state.Capped) != 1 {
		t.Fatalf("state %+v: want h1 promoted, h2 capped", state)
	}
	state.Promoted = append(state.Promoted, "metricml/queue_depth/host=gone/job=app")

	// The restart: the cap now has room for one more, as h2 still meets the open conditions.
	restart := t0.Add(20 * time.Minute)
	after := NewTiers(DefaultRollup(), open, 2)
	after.Restore(state, restart)
	var sent []detect.Signal
	for m := range 12 {
		o, _, held := after.Step(restart.Add(time.Duration(m)*time.Minute), []Group{bad("h1", 3), bad("h2", 3), bad("h3", 3)})
		sent = append(sent, o...)
		if len(held) > 0 {
			t.Errorf("minute %d after the restart: held %+v; the one held before stays held without being reported again", m, held)
		}
	}
	how := map[string]bool{}
	for _, s := range sent {
		how[s.Entity.Scope.Value] = !s.JoinOnly
	}
	if !how["h1"] || how["h2"] || !how["h3"] {
		t.Errorf("after the restart, promoted: %v; want h1 as it was, h2 held back as it was, and h3 in the cap's room", how)
	}
	if st := after.Stats(); st.Promoted != 1 || st.OpenPromoted != 2 || len(after.State().Promotions) != 2 {
		t.Errorf("stats %+v, %d promotions: want one promotion since the restart, h3's, two open promoted, two in the day", st, len(after.State().Promotions))
	}
	after.Step(restart.Add(restoreGrace), []Group{bad("h1", 3), bad("h2", 3), bad("h3", 3)})
	if got := after.State().Promoted; slices.Contains(got, "metricml/queue_depth/host=gone/job=app") || len(got) != 2 {
		t.Errorf("promoted %v an hour after the restart: want the signal that didn't open again forgotten", got)
	}
}

// pull feeds l what src has at the step at, as Prometheus would push it, and steps the tiers to it.
func pull(t *testing.T, l *Live, src Ranger, sel string, at time.Time) Result {
	t.Helper()
	ss, err := src.Range(t.Context(), sel, at, at, l.step)
	if err != nil {
		t.Fatal(err)
	}
	l.Feed(ss)
	return l.StepTo(at)
}

// TestLive is fed two and a half days of history, then a sample a minute through a fault on h1: a join-only signal
// opens at the fault, is promoted once it's lasted, and closes after it.
func TestLive(t *testing.T) {
	fault := t0.Add(56 * time.Hour)
	open := DefaultRollup()
	open.EscapeAfter, open.EscapeRatio, open.Hold = 30*time.Minute, 2, 5*time.Minute
	l, err := NewLive(LiveOptions{Step: time.Minute, Config: DefaultConfig(), Mapping: compose(), Tiers: NewTiers(DefaultRollup(), open, 10)})
	if err != nil {
		t.Fatal(err)
	}
	src := world{fault: fault}
	if err := l.FeedHistory(t.Context(), src, []string{`{job="app"}`}, t0, fault.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if tot := l.Totals(); tot.Series != 2 || tot.Models < 2*16 {
		t.Fatalf("after the history: %+v, want both series with nearly full rings", tot)
	}
	var opened, closed []detect.Signal
	for at := fault.Add(-time.Hour + time.Minute); !at.After(fault.Add(4 * time.Hour)); at = at.Add(time.Minute) {
		res := pull(t, l, src, `{job="app"}`, at)
		opened, closed = append(opened, res.Opened...), append(closed, res.Closed...)
	}
	if len(opened) != 2 || !opened[0].JoinOnly || opened[1].JoinOnly || opened[0].Key() != opened[1].Key() || opened[0].Entity.Scope.Value != "h1" ||
		opened[0].Start.Before(fault) || opened[0].Start.After(fault.Add(5*time.Minute)) {
		t.Fatalf("opened %+v: want one signal on h1 from the fault, join-only, then sent again promoted", opened)
	}
	if len(closed) != 1 || closed[0].End.Before(fault.Add(2*time.Hour)) || len(l.Active()) != 0 {
		t.Errorf("closed %+v, active %+v: want it closed after the fault", closed, l.Active())
	}
	if n := opened[1].Series; len(n) != 1 || n[0].Query != `queue_depth{host="h1", job="app"}` || n[0].Kind != "gauge" || !n[0].Level ||
		n[0].Value <= n[0].Hi || n[0].Since.Before(fault) {
		t.Errorf("the promoted signal's series %+v: want h1's queue, outside its usual range since the fault", n)
	}
}

// TestWindow keeps a training window of values in a ring of exactly as many slots, a slot a step, in order with their
// times: gaps leave empty slots that aren't values; a series scraped less often takes fewer slots; a value off the
// grid lays the ring out again at the smaller step, keeping the values; a value past the window starts it again.
func TestWindow(t *testing.T) {
	values := func(w *window) (ts []time.Time, xs []float64) {
		for at, x := range w.all() {
			ts, xs = append(ts, at), append(xs, x)
		}
		return ts, xs
	}
	var w window
	for m := range 600 {
		if m%7 == 3 {
			continue // a gap
		}
		at := t0.Add(time.Duration(m) * time.Minute)
		w.push(at, float64(m), at.Add(-time.Hour))
	}
	ts, xs := values(&w)
	if len(w.xs) != 61 || w.step != time.Minute || w.len() != len(xs) || w.oldest() != ts[0] {
		t.Fatalf("%d slots at %s, %d values (%d yielded), oldest %s: want 61 at a minute", len(w.xs), w.step, w.len(), len(xs), w.oldest())
	}
	for i, x := range xs {
		m := int(x)
		if m < 539 || m%7 == 3 || !ts[i].Equal(t0.Add(time.Duration(m)*time.Minute)) || (i > 0 && m <= int(xs[i-1])) {
			t.Fatalf("value %d: %v at %v: want the last hour's, in order, at their minutes, none from the gaps", i, x, ts[i])
		}
	}
	if got := w.tail(3); !slices.Equal(got, []float64{596, 597, 599}) {
		t.Errorf("tail %v, want 596, 597 and 599 (598 is a gap)", got)
	}

	// Every 5 minutes: 13 slots an hour; then one value off that grid lays it out at a minute, values kept.
	var five window
	for m := 0; m <= 120; m += 5 {
		at := t0.Add(time.Duration(m) * time.Minute)
		five.push(at, float64(m), at.Add(-time.Hour))
	}
	if len(five.xs) != 13 || five.len() != 13 {
		t.Fatalf("every 5 minutes: %d slots, %d values; want 13", len(five.xs), five.len())
	}
	at := t0.Add(122 * time.Minute)
	five.push(at, 122, at.Add(-time.Hour))
	ts, xs = values(&five)
	if five.step != time.Minute || len(five.xs) != 61 || len(xs) != 13 || xs[0] != 65 || xs[12] != 122 || !ts[12].Equal(at) {
		t.Fatalf("off the grid: step %s, %d slots, values %v: want a minute's grid, 65 to 120 and 122", five.step, len(five.xs), xs)
	}

	// A value past the whole window starts it again; reset empties it, keeping its layout.
	at = t0.Add(20 * time.Hour)
	w.push(at, 1, at.Add(-time.Hour))
	if ts, xs = values(&w); len(xs) != 1 || !ts[0].Equal(at) {
		t.Fatalf("after a long gap: %v at %v, want the one value", xs, ts)
	}
	w.reset()
	if w.len() != 0 || len(w.xs) != 61 || !w.oldest().IsZero() {
		t.Error("reset left values, or lost the layout")
	}
}

// TestWallDisplays: a display groups the wall by a label's values, the series without it in a group of their own,
// shows only the groups it lists, or lays everything out as one block; its layout lists every value with its series
// and the labels the wall can be grouped by; its autopilot picks only among the series it shows, and a series pinned
// that it doesn't show leaves the jury to it.
func TestWallDisplays(t *testing.T) {
	d := New(trimmedConfig(), compose(), nil)
	end := t0.Add(60 * time.Hour)
	for _, h := range []string{"h1", "h2"} {
		run(d, gauge(h), t0, end, func(at time.Time) float64 { return daily(h, at) }, nil)
	}
	run(d, map[string]string{"__name__": "aaa", "host": "h3", "job": "zed"}, t0, end, func(at time.Time) float64 { return daily("h3", at) }, nil)
	run(d, map[string]string{"__name__": "bbb", "job": "zed"}, t0, end, func(at time.Time) float64 { return daily("x", at) }, nil)
	at := end.Add(-time.Minute)
	names := func(l *WallLayout) []string {
		var out []string
		for _, g := range l.Groups {
			out = append(out, g.Name)
		}
		return out
	}

	byHost := d.Wall(at, Display{GroupBy: "host"}, -1, nil)
	if l := byHost.Layout; l == nil || l.GroupBy != "host" || !slices.Equal(names(l), []string{"", "h1", "h2", "h3"}) || len(l.Values) != 4 ||
		!slices.ContainsFunc(l.Labels, func(v WallValue) bool { return v.Value == "host" && v.Series == 3 }) ||
		slices.ContainsFunc(l.Labels, func(v WallValue) bool { return v.Value == "job" }) {
		t.Fatalf("by host: %+v; want the hostless group first, then each host, every value listed, host among the labels", byHost.Layout)
	}
	if fam := byHost.Layout.Groups[3].Families[0]; fam.Job != "zed" || fam.Name != "aaa" {
		t.Errorf("h3's family %+v: want its job beside it", fam)
	}
	only := d.Wall(at, Display{GroupBy: "host", Only: []string{"h1", ""}}, -1, nil)
	if l := only.Layout; !slices.Equal(names(l), []string{"", "h1"}) || len(only.Frame.Pixels) != 2 || only.Frame.Ticker.Series != 2 || len(l.Values) != 4 {
		t.Errorf("only h1 and the hostless: groups %v, %d pixels, ticker %+v, %d values; want those two, every value still listed",
			names(l), len(only.Frame.Pixels), only.Frame.Ticker, len(l.Values))
	}
	flat := d.Wall(at, Display{GroupBy: NoGrouping}, -1, nil)
	if l := flat.Layout; l.GroupBy != "" || !slices.Equal(names(l), []string{""}) || len(flat.Frame.Pixels) != 4 || len(l.Values) != 0 {
		t.Errorf("not grouped: by %q, groups %v, %d pixels, values %v; want one block of all four", l.GroupBy, names(l), len(flat.Frame.Pixels), l.Values)
	}

	// The autopilot of a display that shows only h2 stays on h2, though h1 lights up; the default display's moves to h1.
	h2 := Display{GroupBy: "host", Only: []string{"h2"}}
	if j, ok := d.Jury(at, h2, NoPin); !ok || j.Labels["host"] != "h2" {
		t.Fatalf("h2's display: jury on %v, want h2", j.Labels)
	}
	at = end
	d.Ingest([]query.Series{{Labels: gauge("h1"), Points: []query.Point{{T: at, V: daily("h1", at) + 300}}}})
	if j, _ := d.Jury(at, Display{}, NoPin); j.Labels["host"] != "h1" || j.Why != "newest" {
		t.Errorf("the default display: jury on %v (%s), want h1, newly lit", j.Labels, j.Why)
	}
	if j, _ := d.Jury(at, h2, NoPin); j.Labels["host"] != "h2" {
		t.Errorf("h2's display: jury on %v, want h2 still", j.Labels)
	}
	if j, _ := d.Jury(at, h2, Pin{Key: labelKey(gauge("h1"), "queue_depth"), Layout: -1, Pixel: -1}); j.Why == "pinned" || j.Labels["host"] != "h2" {
		t.Errorf("h1 pinned on h2's display: %s on %v, want the autopilot on h2", j.Why, j.Labels)
	}
	if p, ok := d.Pixel(h2, d.Wall(at, h2, -1, nil).Frame.Layout, 0); !ok || p.Key != labelKey(gauge("h2"), "queue_depth") {
		t.Errorf("h2's display, pixel 0: %+v, want h2's series", p)
	}
}

// TestWallSignalGroups: the wall's signals carry their group under the display, and those of groups it doesn't show
// are left out.
func TestWallSignalGroups(t *testing.T) {
	l, err := NewLive(LiveOptions{Step: time.Minute, Config: DefaultConfig(), Mapping: compose(), Tiers: NewTiers(DefaultRollup(), DefaultRollup(), 10)})
	if err != nil {
		t.Fatal(err)
	}
	ent := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "h1"}, Group: inventory.Ref{Label: "job", Value: "app"}}
	var vs []SeriesView
	for i := range 3 {
		vs = append(vs, SeriesView{Key: strconv.Itoa(i), Labels: gauge("h1"), Ratio: 2, Since: t0, KMeans: true, Established: 48 * time.Hour})
	}
	l.tiers.Step(t0, []Group{{Entity: ent, Family: "queue_depth", Scored: 4, Anomalous: vs}})
	if s := l.Wall(Display{GroupBy: "host"}, -1).Frame.Signals; len(s) != 1 || s[0].Group != "h1" || s[0].Job != "app" {
		t.Errorf("by host: signals %+v, want h1's", s)
	}
	if s := l.Wall(Display{}, -1).Frame.Signals; len(s) != 1 || s[0].Group != "app" {
		t.Errorf("by job: signals %+v, want app's", s)
	}
	if s := l.Wall(Display{GroupBy: "host", Only: []string{"h2"}}, -1).Frame.Signals; len(s) != 0 {
		t.Errorf("only h2: signals %+v, want none", s)
	}
}

// TestWallAndJury: the wall lays series out by job, family and key, and shows each one's state; the jury follows a
// pinned pixel, else the series the newest samples lit, else tours the calm ones.
func TestWallAndJury(t *testing.T) {
	d := New(trimmedConfig(), compose(), nil)
	end := t0.Add(60 * time.Hour)
	for _, h := range []string{"h2", "h1"} {
		run(d, gauge(h), t0, end, func(at time.Time) float64 { return daily(h, at) }, nil)
	}
	run(d, map[string]string{"__name__": "aaa", "host": "h3", "job": "zed"}, end.Add(-30*time.Minute), end, func(time.Time) float64 { return 1 }, nil)
	at := end.Add(-time.Minute)
	w := d.Wall(at, Display{}, -1, nil)
	if w.Layout == nil || len(w.Layout.Groups) != 2 || w.Layout.Groups[0].Name != "app" || w.Layout.Groups[1].Name != "zed" ||
		w.Layout.Entities[w.Layout.Groups[0].Families[0].Entities[0]] != "host=h1/job=app" {
		t.Fatalf("layout %+v: want app before zed, h1 before h2", w.Layout)
	}
	if got := w.Frame.Pixels; len(got) != 3 || got[0] != StateCalm || got[1] != StateCalm || got[2] != StateWarming {
		t.Errorf("pixels %v: want the two calm, the new one warming", got)
	}
	if j, ok := d.Jury(at, Display{}, Pin{Layout: w.Frame.Layout, Pixel: 1}); !ok || j.Why != "pinned" || j.Labels["host"] != "h2" || len(j.Models) == 0 || j.Verdict.Voters == 0 {
		t.Errorf("pinned on h2: %+v", j)
	}
	// Each model's tolerance edges are where its level check starts counting a value as outside its range.
	cfg := trimmedConfig()
	s := d.series[labelKey(gauge("h2"), "queue_depth")]
	j, _ := d.Jury(at, Display{}, Pin{Layout: w.Frame.Layout, Pixel: 1})
	for i, jm := range j.Models {
		m := s.models[i]
		in, out := jm.TolHi-1e-9*max(1, jm.TolHi), jm.TolHi+1e-9*max(1, jm.TolHi)
		if !(jm.TolLo < jm.Lo && jm.TolHi > jm.Hi) ||
			m.levelRatio(in, cfg.LevelMargin, cfg.LevelRelFloor, cfg.LevelCountK, RuleNetdata, false) >= 1 ||
			m.levelRatio(out, cfg.LevelMargin, cfg.LevelRelFloor, cfg.LevelCountK, RuleNetdata, false) < 1 {
			t.Errorf("model %d: tolerance %v–%v around %v–%v doesn't match the level check", i, jm.TolLo, jm.TolHi, jm.Lo, jm.Hi)
		}
	}
	if j, ok := d.Jury(at, Display{}, Pin{Layout: w.Frame.Layout + 1, Pixel: 1}); !ok || j.Why != "tour" {
		t.Errorf("with an old layout and nothing lit: %+v, want a tour", j)
	}
	// h1 spikes: lit, and the hottest.
	at = end
	d.Ingest([]query.Series{{Labels: gauge("h1"), Points: []query.Point{{T: at, V: daily("h1", at) + 300}}}})
	if w := d.Wall(at, Display{}, w.Frame.Layout, nil); w.Layout != nil || w.Frame.Pixels[0]&0xf < StateKMeans || w.Frame.Pixels[0]>>4 == 0 || w.Frame.Ticker.Lit != 1 {
		t.Errorf("after the spike: %+v, want h1 lit far beyond its bar, and no layout again", w)
	}
	if j, ok := d.Jury(at, Display{}, NoPin); !ok || j.Why != "newest" || j.Labels["host"] != "h1" || j.Tape[len(j.Tape)-1] == 'c' {
		t.Errorf("autopilot: %s %s, want h1, the series the newest sample lit, its tape ending lit", j.Why, j.Key)
	}

	// A new series lays the wall out again, moving h2 along: a pin by its pixel in the layout before still finds it,
	// as a click can come before the new layout reaches the viewer; two layouts on, it doesn't. One by its key follows
	// it however often the wall is laid out again, even with an old layout and pixel beside it.
	pinned := func(pin Pin, pixel int) {
		t.Helper()
		j, ok := d.Jury(at, Display{}, pin)
		if !ok || j.Why != "pinned" || j.Key != s.key || j.Layout == w.Frame.Layout || j.Pixel != pixel {
			t.Errorf("%+v: %s on %s, pixel %d of layout %d; want pinned on h2, its pixel %d in the new layout",
				pin, j.Why, j.Key, j.Pixel, j.Layout, pixel)
		}
	}
	old := w.Frame.Layout
	run(d, gauge("h0"), at.Add(-10*time.Minute), at, func(at time.Time) float64 { return daily("h0", at) }, nil)
	pinned(Pin{Layout: old, Pixel: 1}, 2)
	pinned(Pin{Key: s.key, Layout: -1, Pixel: -1}, 2)
	run(d, gauge("h00"), at.Add(-10*time.Minute), at, func(at time.Time) float64 { return daily("h00", at) }, nil)
	if j, _ := d.Jury(at, Display{}, Pin{Layout: old, Pixel: 1}); j.Why == "pinned" {
		t.Errorf("by its pixel two layouts ago: pinned on %s", j.Labels["host"])
	}
	pinned(Pin{Key: s.key, Layout: old, Pixel: 1}, 3)
	if j, _ := d.Jury(at, Display{}, Pin{Key: "no such series", Layout: -1, Pixel: -1}); j.Why == "pinned" {
		t.Errorf("by a key no series has: pinned on %s", j.Key)
	}
}

// TestWallDisplayKeys: displays whose groups would join to the same text are kept apart, so one viewer can't blank
// another's wall; each display's autopilot is kept and let go with its layout, carried to the layout new series make,
// and many displays leave no more than the layouts kept.
func TestWallDisplayKeys(t *testing.T) {
	d := New(trimmedConfig(), compose(), nil)
	end := t0.Add(2 * time.Hour)
	run(d, gauge("h1"), t0, end, func(at time.Time) float64 { return daily("h1", at) }, nil)
	run(d, gauge("h2"), t0, end, func(at time.Time) float64 { return daily("h2", at) }, nil)
	if w := d.Wall(end, Display{GroupBy: "host", Only: []string{"h1\x00h2"}}, -1, nil); len(w.Frame.Pixels) != 0 {
		t.Errorf("a group named h1, NUL, h2: %d pixels, want none", len(w.Frame.Pixels))
	}
	if w := d.Wall(end, Display{GroupBy: "host", Only: []string{"h1", "h2"}}, -1, nil); len(w.Frame.Pixels) != 2 {
		t.Errorf("h1 and h2: %d pixels, want both, not the other display's layout", len(w.Frame.Pixels))
	}

	for i := range 2 * maxDisplays {
		d.Jury(end, Display{GroupBy: "host", Only: []string{"h1", strconv.Itoa(i)}}, NoPin)
	}
	if len(d.walls) != maxDisplays {
		t.Errorf("after %d displays: %d layouts kept, want %d", 2*maxDisplays, len(d.walls), maxDisplays)
	}
	h1 := Display{GroupBy: "host", Only: []string{"h1"}}
	d.Jury(end, h1, NoPin)
	before := d.walls[h1.key()]
	run(d, gauge("h3"), end.Add(-time.Hour), end, func(at time.Time) float64 { return daily("h3", at) }, nil)
	d.Jury(end, h1, NoPin)
	after := d.walls[h1.key()]
	if before == nil || after == nil || after == before || after.pilot == nil || after.pilot != before.pilot {
		t.Errorf("laid out again for a new series: layout %p then %p, autopilot %p then %p; want a new layout, the same autopilot",
			before, after, pilotOf(before), pilotOf(after))
	}
}

func pilotOf(o *wallOrder) *autopilot {
	if o == nil {
		return nil
	}
	return o.pilot
}

// TestWallViewersAtOnce: viewers read the wall and the jury at once, under the models' read lock, while new series
// lay it out again; the race detector checks the layout they share.
func TestWallViewersAtOnce(t *testing.T) {
	d := New(trimmedConfig(), compose(), nil)
	end := t0.Add(2 * time.Hour)
	run(d, gauge("h1"), t0, end, func(at time.Time) float64 { return daily("h1", at) }, nil)
	run(d, gauge("h2"), t0, end, func(at time.Time) float64 { return daily("h2", at) }, nil)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if w := d.Wall(end, Display{}, -1, nil); w.Layout == nil || len(w.Frame.Pixels) != 2 {
				t.Errorf("wall %+v, want both series", w)
			}
			d.Jury(end, Display{}, NoPin)
		})
	}
	wg.Wait()
}

// TestRestore: a checkpoint saves the series that changed and the intervals that ended; a detector restored from it
// has the same models, exactly, as they're kept as they're saved, and goes on as the first would: it finds the same
// fault, with no learning again.
func TestRestore(t *testing.T) {
	cfg := DefaultConfig()
	a := New(cfg, compose(), nil)
	labels := gauge("h1")
	stop := t0.Add(60 * time.Hour)
	run(a, labels, t0, stop, func(at time.Time) float64 {
		if at.After(t0.Add(50*time.Hour)) && at.Before(t0.Add(50*time.Hour+30*time.Minute)) {
			return daily("h1", at) + 100 // a fault that ends: an interval
		}
		return daily("h1", at)
	}, nil)
	saved, ended := a.Checkpoint(false, t0)
	if len(saved) != 1 || len(ended) == 0 || ended[0].Key != labelKey(labels, "queue_depth") {
		t.Fatalf("checkpoint: %d saved, intervals %+v; want the series and its fault", len(saved), ended)
	}
	if again, ivs := a.Checkpoint(false, t0); len(again) != 0 || len(ivs) != 0 {
		t.Errorf("a second checkpoint with nothing new: %d saved, %d intervals", len(again), len(ivs))
	}
	if all, _ := a.Checkpoint(true, t0); len(all) != 1 {
		t.Errorf("a full checkpoint: %d saved, want 1", len(all))
	}

	b := New(cfg, compose(), nil)
	if n := b.Restore(append(saved, Saved{Key: "broken", Data: []byte{9, 9}}), ended, stop); n != 1 {
		t.Fatalf("restored %d, want 1: the broken state left out", n)
	}
	sa, sb := a.series[labelKey(labels, "queue_depth")], b.series[labelKey(labels, "queue_depth")]
	if sb == nil || len(sb.models) != len(sa.models) || sb.kind != sa.kind || sb.labels.get("host") != "h1" || sb.entity != sa.entity || len(sb.intervals) == 0 {
		t.Fatalf("restored %+v", sb)
	}
	for i := range sb.models {
		if sb.models[i] != sa.models[i] {
			t.Fatalf("model %d: %+v, want %+v", i, sb.models[i], sa.models[i])
		}
	}
	// A state saved in format 1, which also had the trimmed rule's fields, restores the same models.
	if old, err := decode(sa.key, encodeFormat1(sa)); err != nil || !slices.Equal(old.models, sa.models) || old.step != sa.step {
		t.Fatalf("format 1: %v, models %+v", err, old)
	}
	// Both go on through the same hour, the restored one after reading the hours a restart reads: a level shift on h1.
	refill := stop.Add(-cfg.TrainWindow)
	run(b, labels, refill, stop, func(at time.Time) float64 { return daily("h1", at) }, nil)
	shifted := func(at time.Time) float64 { return daily("h1", at) + 200 }
	var hitA, hitB bool
	for at := stop; at.Before(stop.Add(30 * time.Minute)); at = at.Add(time.Minute) {
		run(a, labels, at, at.Add(time.Minute), shifted, nil)
		run(b, labels, at, at.Add(time.Minute), shifted, nil)
		hitA = hitA || len(a.Groups(at, RuleNetdata)[0].Anomalous) > 0
		hitB = hitB || len(b.Groups(at, RuleNetdata)[0].Anomalous) > 0
	}
	if !hitA || !hitB || b.Totals().Models != a.Totals().Models {
		t.Errorf("after the restart: the first found the shift %v, the restored %v; models %d and %d", hitA, hitB, a.Totals().Models, b.Totals().Models)
	}
}

// TestRestoreRecordsOnce: the hours a restart reads again score the samples again, which rebuilds where each series
// stands, but an interval that ended by the last checkpoint is in the store already and isn't recorded twice; one that
// ends after it is.
func TestRestoreRecordsOnce(t *testing.T) {
	cfg := DefaultConfig()
	labels := gauge("h1")
	stop := t0.Add(60 * time.Hour)
	fault := func(from time.Time) func(time.Time) float64 {
		return func(at time.Time) float64 {
			if !at.Before(from) && at.Before(from.Add(30*time.Minute)) {
				return daily("h1", at) + 100
			}
			return daily("h1", at)
		}
	}
	a := New(cfg, compose(), nil)
	run(a, labels, t0, stop, fault(t0.Add(57*time.Hour)), nil)
	saved, ended := a.Checkpoint(false, t0)
	if last := ended[len(ended)-1]; last.From.Before(t0.Add(57 * time.Hour)) {
		t.Fatalf("intervals %+v: want the fault's last", ended)
	}

	b := New(cfg, compose(), nil)
	b.Restore(saved, ended, stop)
	run(b, labels, stop.Add(-cfg.TrainWindow), stop, fault(t0.Add(57*time.Hour)), nil)
	// h2 wasn't restored: it learns from all of its history, and records its intervals, which nothing saved.
	h2 := gauge("h2")
	run(b, h2, t0, stop, func(at time.Time) float64 {
		if !at.Before(t0.Add(57*time.Hour)) && at.Before(t0.Add(57*time.Hour+30*time.Minute)) {
			return daily("h2", at) + 100
		}
		return daily("h2", at)
	}, nil)
	key := labelKey(labels, "queue_depth")
	_, again := b.Checkpoint(false, t0)
	for _, iv := range again {
		if iv.Key == key {
			t.Errorf("h1's fault, read again, recorded twice: %+v", iv)
		}
	}
	if len(again) == 0 || again[len(again)-1].Key != labelKey(h2, "queue_depth") || len(b.series[key].intervals) != 1 {
		t.Errorf("after the history: %+v to save, h1 with %d in memory; want h2's fault, and h1's one restored", again, len(b.series[key].intervals))
	}
	run(b, labels, stop, stop.Add(time.Hour), fault(stop.Add(10*time.Minute)), nil)
	if _, ivs := b.Checkpoint(false, t0); len(ivs) != 1 || !ivs[0].From.After(stop) {
		t.Errorf("a fault after the restart: %+v, want it recorded", ivs)
	}
}

// encodeFormat1 writes s as format 1 did, with the trimmed rule's fields (zero here), for TestRestore.
func encodeFormat1(s *series) []byte {
	b := []byte{1}
	str := func(v string) {
		b = binary.AppendUvarint(b, uint64(len(v)))
		b = append(b, v...)
	}
	f32 := func(v float32) { b = binary.LittleEndian.AppendUint32(b, math.Float32bits(v)) }
	f64 := func(v float64) { b = binary.LittleEndian.AppendUint64(b, math.Float64bits(v)) }
	str(s.family)
	b = append(b, byte(s.kind))
	b = binary.AppendUvarint(b, uint64(len(s.labels)))
	for _, l := range s.labels {
		str(l.name.Value())
		str(l.value.Value())
	}
	b = append(b, 0) // flags
	b = binary.AppendVarint(b, s.first.asTime().Unix())
	b = binary.AppendVarint(b, int64(s.step/time.Second))
	b = binary.AppendVarint(b, s.lastTrain.asTime().Unix())
	b = binary.AppendUvarint(b, uint64(s.keptOld))  //nolint:gosec // a count
	b = binary.AppendUvarint(b, uint64(s.absorbed)) //nolint:gosec // a count
	b = binary.AppendUvarint(b, uint64(len(s.models)))
	for _, m := range s.models {
		b = binary.AppendVarint(b, m.from)
		b = binary.AppendVarint(b, m.to)
		for _, c := range m.Centres {
			for _, v := range c {
				f32(v)
			}
		}
		f32(m.MinDist)
		f32(m.MaxDist)
		f32(0.5) // the trimmed rule's bar
		f64(m.Lo)
		f64(m.Hi)
		f64(m.Lo + 1) // and its range
		f64(m.Hi - 1)
		if m.Integer {
			b = append(b, 1)
		} else {
			b = append(b, 0)
		}
	}
	return b
}

// TestSizes keeps a series at 640 bytes, a model at 104 and a window slot at 8: a series has 18 models and 361 slots,
// so a field added shows here what it costs every series.
func TestSizes(t *testing.T) {
	if n := reflect.TypeFor[series]().Size(); n != 640 {
		t.Errorf("a series is %d bytes, want 640", n)
	}
	if n := reflect.TypeFor[Model]().Size(); n != 104 {
		t.Errorf("a model is %d bytes, want 104: 18 of them a series", n)
	}
	if n := reflect.TypeFor[float64]().Size(); n != 8 {
		t.Errorf("a window slot is %d bytes, want 8: 361 of them a series", n)
	}
}

// manySeries is a world of n series with a point at every step, recording the ranges read.
type manySeries struct {
	n      int
	ranges *[][2]time.Time
}

func (w manySeries) Range(_ context.Context, _ string, start, end time.Time, step time.Duration) ([]query.Series, error) {
	*w.ranges = append(*w.ranges, [2]time.Time{start, end})
	out := make([]query.Series, w.n)
	for i := range out {
		out[i].Labels = map[string]string{"__name__": "x", "i": strconv.Itoa(i)}
		for t := start; !t.After(end); t = t.Add(step) {
			out[i].Points = append(out[i].Points, query.Point{T: t, V: 1})
		}
	}
	return out, nil
}

// TestReadAheadSlices: history is read in slices that together cover it, each once: the first an hour at most, to
// count the series; then the chunk for a few series, and fewer steps for many, about sliceBudget points a slice.
func TestReadAheadSlices(t *testing.T) {
	for _, tc := range []struct {
		n         int
		wantSteps int // the slices' steps after the first
	}{{n: 10, wantSteps: 360}, {n: 20_000, wantSteps: sliceBudget / 20_000}} {
		var ranges [][2]time.Time
		o := ReplayOptions{Selectors: []string{"x"}, From: t0, To: t0.Add(12*time.Hour - time.Minute), Step: time.Minute, Chunk: 6 * time.Hour}
		for c := range readAhead(t.Context(), manySeries{tc.n, &ranges}, o) {
			if c.err != nil {
				t.Fatal(c.err)
			}
		}
		next := o.From
		for i, r := range ranges {
			steps := int(r[1].Sub(r[0])/time.Minute) + 1
			switch {
			case !r[0].Equal(next):
				t.Fatalf("%d series: slice %d starts at %s, want %s: no gap, no overlap", tc.n, i, r[0], next)
			case i == 0 && steps != 60:
				t.Errorf("%d series: the first slice takes %d steps, want an hour's", tc.n, steps)
			case i > 0 && r[1].Before(o.To) && steps != tc.wantSteps:
				t.Errorf("%d series: slice %d takes %d steps, want %d", tc.n, i, steps, tc.wantSteps)
			}
			next = r[1].Add(time.Minute)
		}
		if !next.Equal(o.To.Add(time.Minute)) {
			t.Errorf("%d series: the slices end at %s, want %s", tc.n, next, o.To)
		}
	}
}

// TestAutopilot: with nobody pinning a series, the jury moves at most every autopilotDwell to the most interesting of
// the series the samples fed since it last looked lit: one that has just lit before one lit for hours with a ratio
// pinned at its cap; meanwhile, and with nothing new lit, it stays on the series it shows while that's lit; when that
// goes calm, the hottest lit series it hasn't shown lately; with none lit, a calm one.
func TestAutopilot(t *testing.T) {
	d := New(DefaultConfig(), compose(), nil)
	at := t0.Add(50 * time.Hour)
	mk := func(host string, fed uint32, ratio float64, newlyLit bool) *series {
		s := d.lookup(gauge(host), "queue_depth", KindGauge, []query.Point{{T: at}})
		s.step, s.fed, s.taped = time.Minute, fed, 2
		s.last = verdict{t: instantOf(at), x: 1, scored: true, ruling: ruling{level: ratio > 0, lvRatio: ratio}}
		switch {
		case ratio > 0 && newlyLit:
			s.tapeLV = 0b01
		case ratio > 0:
			s.tapeLV = 0b11
		}
		return s
	}
	pick := func(after time.Duration) JuryView {
		t.Helper()
		j, ok := d.Jury(at.Add(after), Display{}, NoPin)
		if !ok {
			t.Fatal("no jury")
		}
		return j
	}
	mk("h1", 1, ratioCap, false) // lit for hours, a range of zero width
	mk("h2", 1, 1.5, true)
	mk("h3", 1, 0, false)
	d.feeds = 1
	if j := pick(0); j.Labels["host"] != "h2" || j.Why != "newest" {
		t.Fatalf("first: %s %s, want h2, just lit, over h1's capped ratio", j.Labels["host"], j.Why)
	}
	h4 := mk("h4", 2, 2, true)
	d.feeds = 2
	if j := pick(10 * time.Second); j.Labels["host"] != "h2" {
		t.Errorf("within the dwell: %s, want h2 still", j.Labels["host"])
	}
	if j := pick(16 * time.Second); j.Labels["host"] != "h4" || j.Why != "newest" {
		t.Errorf("past the dwell: %s %s, want h4, the newest lit", j.Labels["host"], j.Why)
	}
	if j := pick(32 * time.Second); j.Labels["host"] != "h4" {
		t.Errorf("nothing new: %s, want h4 while it's lit", j.Labels["host"])
	}
	h4.last.level, h4.tapeLV = false, 0b10
	if j := pick(48 * time.Second); j.Labels["host"] != "h1" || j.Why != "hottest" {
		t.Errorf("h4 calm: %s %s, want h1, the lit one not shown lately", j.Labels["host"], j.Why)
	}
	for _, s := range d.series {
		s.last.level = false
	}
	if j := pick(64 * time.Second); j.Why != "tour" {
		t.Errorf("none lit: %s %s, want a tour", j.Labels["host"], j.Why)
	}
}

// TestPositions: a detector restored from a stop's checkpoint and positions scores the next samples exactly as the
// one that went on without stopping, until the next training, which learns from a shorter window; restored without
// the positions, its runs start again, unscored for their first samples; a position of another format, or without its
// series, is left out.
func TestPositions(t *testing.T) {
	cfg := DefaultConfig()
	d := New(cfg, compose(), nil)
	hosts := []string{"h1", "h2"}
	value := daily
	end := t0.Add(60 * time.Hour)
	for _, h := range hosts {
		run(d, gauge(h), t0, end, func(at time.Time) float64 { return value(h, at) }, nil)
	}
	// The next training of either series: compared up to it.
	nextTrain := func() time.Time {
		next := forever
		for _, s := range d.series {
			if n := s.lastTrain.asTime().Add(cfg.TrainEvery); n.Before(next) {
				next = n
			}
		}
		return next
	}
	for nextTrain().Sub(end) < 40*time.Minute {
		for _, h := range hosts {
			run(d, gauge(h), end, end.Add(time.Hour), func(at time.Time) float64 { return value(h, at) }, nil)
		}
		end = end.Add(time.Hour)
	}
	saved, ended := d.Checkpoint(true, t0)
	ps := d.Positions()
	restore := func(positions []Position) (*Detector, int) {
		r := New(cfg, compose(), nil)
		if n := r.Restore(saved, ended, end); n != len(hosts) {
			t.Fatalf("restored %d series, want %d", n, len(hosts))
		}
		return r, r.Resume(positions)
	}
	resumed, n := restore(ps)
	if n != len(hosts) {
		t.Fatalf("resumed %d series, want %d", n, len(hosts))
	}
	cold, _ := restore(nil)

	// h1 steps up 15 minutes in, so the verdicts have bits to agree on.
	value = func(h string, at time.Time) float64 {
		if h == "h1" && !at.Before(end.Add(15*time.Minute)) {
			return daily(h, at) + 300
		}
		return daily(h, at)
	}
	stop := nextTrain()
	lit := false
	for at := end; at.Before(stop); at = at.Add(time.Minute) {
		for _, h := range hosts {
			batch := []query.Series{{Labels: gauge(h), Points: []query.Point{{T: at, V: value(h, at)}}}}
			for _, x := range []*Detector{d, resumed, cold} {
				x.Ingest(batch)
			}
		}
		for _, h := range hosts {
			key := labelKey(gauge(h), "queue_depth")
			want, got, c := d.series[key], resumed.series[key], cold.series[key]
			if got.last != want.last || got.state != want.state || got.tapeKM != want.tapeKM || got.tapeLV != want.tapeLV {
				t.Fatalf("%s at %s: resumed %+v %+v, want %+v %+v as without a stop", h, at, got.last, got.state, want.last, want.state)
			}
			lit = lit || want.last.kmeans || want.last.level
			if since := at.Sub(end) / time.Minute; since < history-1 && c.last.scored {
				t.Fatalf("%s at %s: scored without its position, %d samples in", h, at, since+1)
			}
		}
	}
	if !lit {
		t.Error("nothing lit: the comparison saw no bits")
	}

	// A position of another format, and one without its series, are left out.
	odd := []Position{{Key: ps[0].Key, Data: append([]byte{99}, ps[0].Data[1:]...)}, {Key: "no such series", Data: ps[1].Data}}
	if _, n := restore(odd); n != 0 {
		t.Errorf("put back %d odd positions, want none", n)
	}
}

// TestTrainingSlots: series that start together, as after a restart, when every window fills again at once, train
// their first models together, then each at a slot of its own in the cycle, every TrainEvery from then on: so their
// trainings, and the states a checkpoint saves, spread over the cycle rather than coming all at once every TrainEvery.
// A series with models whose window holds too few values waits for its next slot, not half an hour.
func TestTrainingSlots(t *testing.T) {
	cfg := DefaultConfig()
	d := New(cfg, compose(), nil)
	end := t0.Add(20 * time.Hour)
	var hosts []string
	for i := range 24 {
		h := "h" + strconv.Itoa(i)
		hosts = append(hosts, h)
		run(d, gauge(h), t0, end, func(at time.Time) float64 { return daily(h, at) }, nil)
	}
	every := int64(cfg.TrainEvery / time.Second)
	buckets := map[int64]bool{}
	for _, h := range hosts {
		s := d.series[labelKey(gauge(h), "queue_depth")]
		if len(s.models) < 4 {
			t.Fatalf("%s: %d models in 20 hours", h, len(s.models))
		}
		first := s.models[0].to
		for i, m := range s.models[1:] {
			if i > 0 && m.to-s.models[i].to != every {
				t.Errorf("%s: models %d and %d trained %s apart, want %s", h, i, i+1, time.Duration(m.to-s.models[i].to)*time.Second, cfg.TrainEvery)
			}
		}
		if gap := s.models[1].to - first; gap < every/2 || gap > every*3/2 {
			t.Errorf("%s: its second model %s after its first, want between half a cycle and one and a half", h, time.Duration(gap)*time.Second)
		}
		buckets[(s.models[len(s.models)-1].to%every)/600] = true
	}
	// 24 series over 18 ten-minute buckets: a hash spreads them over about 13.
	if len(buckets) < 9 {
		t.Errorf("the series' trainings fall in %d of the cycle's 18 ten-minute buckets: want them spread", len(buckets))
	}

	// After a restart, a series with models whose window holds too few values at its slot waits for the next one.
	s := d.series[labelKey(gauge("h0"), "queue_depth")]
	s.win.reset()
	at := s.nextSlot(s.lastTrain, cfg.TrainEvery).asTime()
	s.train(d, at)
	if want := s.nextSlot(instantOf(at), cfg.TrainEvery); s.nextTry != want || time.Duration(want-instantOf(at)) != cfg.TrainEvery {
		t.Errorf("after too few values at its slot: next try %v, want the next slot %v, a cycle on", s.nextTry.asTime(), want.asTime())
	}
}
