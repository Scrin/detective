package metricml

import (
	"context"
	"hash/fnv"
	"math"
	"strconv"
	"strings"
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
	c, minDist, maxDist, p99Dist := train(vs, 100, 1)
	lo, hi := c[0][0], c[1][0]
	if lo > hi {
		lo, hi = hi, lo
	}
	if math.Abs(lo-0.01) > 0.01 || math.Abs(hi-10.02) > 0.02 || maxDist > 0.1 || minDist > p99Dist || p99Dist > maxDist {
		t.Errorf("centres %v, distances %v to %v (99th percentile %v): want one near 0 and one near 10, all close", c, minDist, maxDist, p99Dist)
	}
	if c2, _, _, _ := train(vs, 100, 1); c2 != c {
		t.Error("the same data and seed trained another model")
	}
}

func TestClassify(t *testing.T) {
	types := map[string]string{"http_duration_seconds": "histogram", "pg_stat_activity_count": "gauge", "requests": "counter"}
	for _, tc := range []struct {
		name string
		want typing
	}{
		{"node_cpu_seconds_total", typing{kind: KindRate, family: "node_cpu_seconds_total"}},
		{"requests_total", typing{kind: KindRate, family: "requests_total"}},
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
		if x, ok := rate.transform(t0.Add(time.Duration(i)*time.Minute), v, 0); ok {
			got = append(got, x)
		}
	}
	if len(got) != 3 || got[0] != 1 || got[1] != 2 || got[2] != 0.5 {
		t.Errorf("rates %v, want 1 2 0.5", got)
	}
	mean := &series{kind: KindMean}
	got = got[:0]
	for i, p := range [][2]float64{{0, 0}, {3, 10}, {3, 10}, {9, 20}} { // sum, count
		if x, ok := mean.transform(t0.Add(time.Duration(i)*time.Minute), p[0], p[1]); ok {
			got = append(got, x)
		}
	}
	if len(got) != 2 || got[0] != 0.3 || got[1] != 0.6 {
		t.Errorf("means %v, want 0.3 then 0.6 (none for the interval with nothing observed)", got)
	}
	age := &series{kind: KindAge}
	if x, _ := age.transform(t0, float64(t0.Add(-90*time.Second).Unix()), 0); x != 90 {
		t.Errorf("age %v, want 90", x)
	}
}

func TestPairs(t *testing.T) {
	d := New(DefaultConfig(), compose(), nil)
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
	d := New(DefaultConfig(), compose(), nil)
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
	d := New(DefaultConfig(), compose(), nil)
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

// TestPercentileRule: a spike before the first model is learned by it, so for as long as that model is in the ring
// Netdata's rule can't call a later, smaller fault unusual: the model's bar is the spike. The percentile rule trims
// the spike and sees the fault. Without the spike both see it. The step is 15 s, so a window's 1,000-odd vectors put
// the spike's 9 above the 99th percentile.
func TestPercentileRule(t *testing.T) {
	spike, fault := t0.Add(10*time.Minute), t0.Add(30*time.Hour)
	// seen reports whether each rule found the series anomalous within 5 minutes of the fault, and the first model.
	seen := func(withSpike bool) (nd, p99 bool, first *Model) {
		cfg := DefaultConfig()
		cfg.MinTrainVectors = 1000 // the first model on about 4 hours, as later ones, not on the first 15 minutes
		d := New(cfg, compose(), nil)
		labels := gauge("h1")
		for at := t0; !at.After(fault.Add(5 * time.Minute)); at = at.Add(15 * time.Second) {
			v := daily("h1", at)
			switch {
			case withSpike && at.Equal(spike):
				v += 500
			case !at.Before(fault) && at.Before(fault.Add(2*time.Minute)):
				v += 40
			}
			d.Ingest([]query.Series{{Labels: labels, Points: []query.Point{{T: at, V: v}}}})
			if at.Before(fault) {
				continue
			}
			nd = nd || len(d.Groups(at, RuleNetdata)[0].Anomalous) > 0
			p99 = p99 || len(d.Groups(at, RuleP99)[0].Anomalous) > 0
		}
		return nd, p99, d.series[labelKey(labels, "queue_depth")].models[0]
	}
	if nd, p99, _ := seen(false); !nd || !p99 {
		t.Fatalf("without the spike: anomalous under Netdata's rule %v, the percentile rule %v; want both", nd, p99)
	}
	nd, p99, first := seen(true)
	if !first.From.Equal(t0) || first.MaxDist < 10*first.P99Dist || first.PHi > 200 || first.Hi < 500 {
		t.Fatalf("the first model %+v: want the spike in its window, setting its farthest distance and highest value but not its percentiles", first)
	}
	if nd {
		t.Error("anomalous under Netdata's rule: want the fault hidden by the model that learned the spike")
	}
	if !p99 {
		t.Error("not anomalous under the percentile rule within 5 minutes of the fault")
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
		Warmup: 48 * time.Hour, Config: DefaultConfig(), Rollups: []RollupConfig{DefaultRollup(), tight}, Mapping: compose(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Totals.Series != 2 || len(rep.Signals) != 2 || len(rep.P99Signals) != 2 {
		t.Fatalf("totals %+v, %d and %d signal lists", rep.Totals, len(rep.Signals), len(rep.P99Signals))
	}
	for rule, sigs := range map[string][]detect.Signal{"netdata": rep.Signals[0], "p99": rep.P99Signals[0]} {
		if len(sigs) == 0 || sigs[0].Entity.Scope.Value != "h1" || sigs[0].Start.Before(fault) || sigs[0].Start.After(fault.Add(5*time.Minute)) {
			t.Fatalf("%s: signals %+v: want the first on h1 from the fault", rule, sigs)
		}
	}
	sigs := rep.Signals[0]
	if len(sigs) != 1 || sigs[0].End.Before(fault.Add(2*time.Hour)) {
		t.Fatalf("signals %+v: want one on h1 from the fault to after its end", sigs)
	}
	var p99 SeriesStats
	for _, s := range rep.Series {
		p99.P99KMeans += s.P99KMeans
		p99.P99Anomalous += s.P99Anomalous
	}
	if p99.P99KMeans == 0 || p99.P99Anomalous == 0 {
		t.Errorf("percentile rule stats %+v: want bits and anomalous samples counted", p99)
	}
	ms := MatchEvents([]Event{{At: fault.Add(time.Minute), Scope: "h1", Kind: "alert", Name: "QueueHigh"}, {At: fault, Scope: "h2"}}, sigs, 30*time.Minute)
	if len(ms) != 2 || len(ms[0].Signals)+len(ms[1].Signals) != 1 {
		t.Errorf("matches %+v: want the h1 event matched, the h2 one not", ms)
	}
}
