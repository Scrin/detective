package metricml

import (
	"fmt"
	"maps"
	"runtime"
	"slices"
	"testing"
	"time"
	"weak"

	"github.com/Scrin/detective/internal/metricml/remotewrite"
	"github.com/Scrin/detective/internal/query"
)

// sender is one series fed by feedAll: its labels, and its value at a minute, or false while it sends nothing.
type sender struct {
	labels map[string]string
	value  func(t time.Time) (float64, bool)
}

// until sends daily(key) until end, and nothing from then on.
func until(labels map[string]string, key string, end time.Time) sender {
	return sender{labels, func(t time.Time) (float64, bool) { return daily(key, t), t.Before(end) }}
}

// feedAll feeds the series that send each minute from `from` up to `to` in one batch a minute, as pushes come.
func feedAll(d *Detector, from, to time.Time, ss ...sender) {
	for t := from; t.Before(to); t = t.Add(time.Minute) {
		var batch []query.Series
		for _, s := range ss {
			if v, ok := s.value(t); ok {
				batch = append(batch, query.Series{Labels: s.labels, Points: []query.Point{{T: t, V: v}}})
			}
		}
		if len(batch) > 0 {
			d.Ingest(batch)
		}
	}
}

func key(labels map[string]string) string { return labelKey(labels, labels["__name__"]) }

// TestForget: the series silent for longer than the time given, while others went on sending, are let go, and only
// they: their keys are named once for their saved states to be deleted, the span of one anomalous when it went
// silent ends at its last sample, what they counted stays in the totals, and the wall is laid out again without them.
// One that comes back is new.
func TestForget(t *testing.T) {
	d := New(DefaultConfig(), compose(), nil)
	end := t0.Add(60 * time.Hour)
	gone := end.Add(-25 * time.Hour)
	// h3 goes silent while anomalous: its last 20 minutes far above its usual values.
	h3 := sender{gauge("h3"), func(at time.Time) (float64, bool) {
		if at.After(gone.Add(-20 * time.Minute)) {
			return 900, at.Before(gone)
		}
		return daily("h3", at), true
	}}
	feedAll(d, t0, end, until(gauge("h1"), "h1", end), until(gauge("h2"), "h2", gone), h3)
	if s := d.series[key(gauge("h3"))]; s == nil || !s.state.anomalous {
		t.Fatal("h3 isn't anomalous when it goes silent")
	}
	_, _ = d.Checkpoint(true, t0)
	before := d.Totals()
	wall := d.Wall(end, Display{}, -1, nil)

	if n := d.Forget(26 * time.Hour); n != 0 {
		t.Fatalf("let go of %d series silent for 25 hours, with 26 given; want none", n)
	}
	if n := d.Forget(24 * time.Hour); n != 2 {
		t.Fatalf("let go of %d series, want h2 and h3", n)
	}
	keys := d.Forgotten()
	slices.Sort(keys)
	if want := []string{key(gauge("h2")), key(gauge("h3"))}; !slices.Equal(keys, want) {
		t.Errorf("forgotten %v, want %v", keys, want)
	}
	if again := d.Forgotten(); len(again) != 0 {
		t.Errorf("forgotten again: %v", again)
	}
	after := d.Totals()
	if after.Series != 1 || after.Scored != before.Scored || after.Trained != before.Trained || after.KMeans != before.KMeans {
		t.Errorf("totals after %+v, before %+v: want one series, and what the others counted still counted", after, before)
	}
	_, ended := d.Checkpoint(false, t0)
	if len(ended) != 1 || ended[0].Key != key(gauge("h3")) || !ended[0].To.Equal(gone.Add(-time.Minute)) {
		t.Errorf("spans ended %+v: want h3's, ending at its last sample, %s", ended, gone.Add(-time.Minute))
	}
	if w := d.Wall(end, Display{}, wall.Frame.Layout, nil); w.Layout == nil || len(w.Frame.Pixels) != 1 {
		t.Errorf("the wall after: %+v, want it laid out again with h1 alone", w.Layout)
	}

	// h2 comes back: a new series, for the backfill to read the history of.
	d.recordNew = true
	feedAll(d, end, end.Add(5*time.Minute), until(gauge("h1"), "h1", forever), until(gauge("h2"), "h2", forever))
	if s := d.series[key(gauge("h2"))]; s == nil || len(s.models) != 0 || len(d.made) != 1 || d.made[0] != s {
		t.Errorf("h2 back: %v, made %d; want it new, without models, made for the backfill", s != nil, len(d.made))
	}
	// One made and let go before the backfill was asked for its history isn't asked for.
	feedAll(d, end.Add(5*time.Minute), end.Add(25*time.Hour), until(gauge("h1"), "h1", forever))
	if n := d.Forget(24 * time.Hour); n != 1 || len(d.made) != 0 {
		t.Errorf("let go of %d, made %d; want h2 let go again, and nothing made", n, len(d.made))
	}
}

// TestForgetFreesMemory: a series let go is freed though the wall showed it, in the layout before as in the current one,
// and nobody looks at the wall again. A pin or a hover on its place in the layout before finds nothing, and one on the
// place of a series still there finds that.
func TestForgetFreesMemory(t *testing.T) {
	d := New(DefaultConfig(), compose(), nil)
	end := t0.Add(9 * time.Hour)
	h1, h2 := until(gauge("h1"), "h1", forever), until(gauge("h2"), "h2", end)
	byHost := Display{GroupBy: "host"}
	feedAll(d, t0, end, h1, h2)
	d.Wall(end, Display{}, -1, nil)
	d.Wall(end, byHost, -1, nil)
	// h0 is new, and lays the wall out again before h1 and h2: they're in the layout before too.
	h0 := until(gauge("h0"), "h0", forever)
	feedAll(d, end, end.Add(time.Minute), h0, h1)
	last := d.Wall(end, Display{}, -1, nil).Frame.Layout
	place := map[string]int{}
	for i, s := range d.walls[Display{}.key()].series {
		place[s.key] = i
	}
	if o := d.walls[Display{}.key()]; len(o.series) != 3 || len(o.prev) != 2 {
		t.Fatalf("the wall shows %d series, the layout before %d; want 3 and 2", len(o.series), len(o.prev))
	}
	gone, kept := weak.Make(d.series[key(gauge("h2"))]), weak.Make(d.series[key(gauge("h1"))])

	feedAll(d, end.Add(time.Minute), end.Add(3*time.Hour), h0, h1)
	if n := d.Forget(2 * time.Hour); n != 1 {
		t.Fatalf("let go of %d series, want h2", n)
	}
	runtime.GC()
	if gone.Value() != nil {
		t.Error("h2 is still in memory after it was let go")
	}
	if kept.Value() == nil {
		t.Error("h1 isn't in memory, though it wasn't let go")
	}

	now := end.Add(3 * time.Hour)
	if v, ok := d.Pixel(Display{}, last, place[key(gauge("h2"))]); ok {
		t.Errorf("h2's place in the layout before shows %s, want nothing", v.Key)
	}
	if v, ok := d.Pixel(Display{}, last, place[key(gauge("h1"))]); !ok || v.Key != key(gauge("h1")) {
		t.Errorf("h1's place in the layout before shows %q, want h1", v.Key)
	}
	if v, ok := d.Jury(now, Display{}, Pin{Layout: last, Pixel: place[key(gauge("h2"))]}); !ok || v.Why == "pinned" {
		t.Errorf("a pin on h2's place shows %q (%s), want the autopilot's pick", v.Key, v.Why)
	}
	if v, ok := d.Jury(now, Display{}, Pin{Layout: last, Pixel: place[key(gauge("h1"))]}); !ok || v.Why != "pinned" || v.Key != key(gauge("h1")) {
		t.Errorf("a pin on h1's place shows %q (%s), want h1, pinned", v.Key, v.Why)
	}
	runtime.KeepAlive(d)
}

// TestForgetBreaks: a time no data comes isn't silence: not a break in all of it, nor in one HA cluster's, nor the
// time before a restart, though the series sent nothing then.
func TestForgetBreaks(t *testing.T) {
	end := t0.Add(30 * time.Hour)

	// Nothing comes for 30 hours, then only h1: h2 is silent from when data comes again.
	d := New(DefaultConfig(), compose(), nil)
	feedAll(d, t0, end, until(gauge("h1"), "h1", forever), until(gauge("h2"), "h2", forever))
	if n := d.Forget(time.Hour); n != 0 {
		t.Fatalf("let go of %d series while all were sending, want none", n)
	}
	back := end.Add(30 * time.Hour)
	feedAll(d, back, back.Add(23*time.Hour), until(gauge("h1"), "h1", forever))
	if n := d.Forget(24 * time.Hour); n != 0 {
		t.Errorf("let go of %d series after 30 hours without data and 23 hours of h1's, want none", n)
	}
	feedAll(d, back.Add(23*time.Hour), back.Add(25*time.Hour), until(gauge("h1"), "h1", forever))
	if n := d.Forget(24 * time.Hour); n != 1 {
		t.Errorf("let go of %d series after 25 hours of h1's data, want h2", n)
	}

	// One HA cluster sends nothing while the other sends: its series aren't silent, not even after a day, a site's
	// outage; once the cluster has sent nothing for a week, it's gone, its series and its clock.
	d = New(DefaultConfig(), compose(), nil)
	d.clusterLabel = "zone"
	a := map[string]string{"__name__": "queue_depth", "host": "h1", "job": "app", "zone": "z1"}
	b := map[string]string{"__name__": "queue_depth", "host": "h2", "job": "app", "zone": "z2"}
	feedAll(d, t0, end, until(a, "a", forever), until(b, "b", t0.Add(2*time.Hour)))
	if n := d.Forget(24 * time.Hour); n != 0 {
		t.Errorf("let go of %d series of a cluster that sent nothing for 28 hours of the other's data, want none", n)
	}
	saved, _ := d.Checkpoint(true, t0)
	week := t0.Add(2*time.Hour + clusterGoneAfter)
	feedAll(d, end, week.Add(-time.Hour), until(a, "a", forever))
	if n := d.Forget(24 * time.Hour); n != 0 {
		t.Errorf("let go of %d series of a cluster that sent nothing for a week less an hour, want none", n)
	}
	feedAll(d, week.Add(-time.Hour), week.Add(time.Hour), until(a, "a", forever))
	if n := d.Forget(24 * time.Hour); n != 1 || d.series[key(a)] == nil || d.series[key(b)] != nil || d.clocks["z2"] != nil {
		t.Errorf("let go of %d series after z2 sent nothing for a week of z1's data, z2's clock %v; want h2, and the clock gone", n, d.clocks["z2"])
	}

	// A series a restart restored, which hasn't sent since, is let go once others have sent long enough after the
	// start, not counting the time before it.
	r := New(DefaultConfig(), compose(), nil)
	if n := r.Restore(saved, nil, end); n != 2 {
		t.Fatalf("restored %d, want 2", n)
	}
	if n := r.Forget(time.Hour); n != 0 {
		t.Errorf("let go of %d restored series before any data came, want none", n)
	}
	h9 := map[string]string{"__name__": "queue_depth", "host": "h9", "job": "app"}
	feedAll(r, end.Add(48*time.Hour), end.Add(73*time.Hour), until(h9, "h9", forever))
	if n := r.Forget(24 * time.Hour); n != 2 {
		t.Errorf("let go of %d restored series after 25 hours of others' data, want both", n)
	}
}

// TestMakeRoom: past the limit, the series quiet longest are let go, down to 95% of it, and only those quiet at least
// 15 minutes; their keys are named for their saved states to be deleted.
func TestMakeRoom(t *testing.T) {
	d := New(DefaultConfig(), compose(), nil)
	var ss []sender
	for i := range 30 {
		h := fmt.Sprintf("h%02d", i)
		end := forever
		if i >= 10 {
			end = t0.Add(time.Duration(i) * 10 * time.Minute) // h10 stops at 100 minutes, h29 at 290
		}
		ss = append(ss, until(gauge(h), h, end))
	}
	feedAll(d, t0, t0.Add(5*time.Hour), ss...)
	if n := d.MakeRoom(30); n != 0 {
		t.Errorf("at the limit: let go of %d, want none", n)
	}
	if n := d.MakeRoom(20); n != 11 || len(d.series) != 19 {
		t.Errorf("30 series, limit 20: let go of %d, %d left; want 11, 19 left", n, len(d.series))
	}
	gone := d.Forgotten()
	for i := range 30 {
		_, kept := d.series[key(gauge(fmt.Sprintf("h%02d", i)))]
		if want := i < 10 || i >= 21; kept != want {
			t.Errorf("h%02d kept %t, want %t: the senders and the 9 quiet least kept", i, kept, want)
		}
	}
	if len(gone) != 11 {
		t.Errorf("named %d to delete, want 11", len(gone))
	}
	// h29 last sent 10 minutes ago and stays, with the senders, over the limit; h21 to h28 are let go.
	if n := d.MakeRoom(5); n != 8 || len(d.series) != 11 || d.series[key(gauge("h29"))] == nil {
		t.Errorf("limit 5: let go of %d, %d left; want 8, the senders and h29, quiet under 15 minutes, left", n, len(d.series))
	}
}

// TestDropClocks: a source's clock goes once none of its series are left, whether let go for room or never made, as
// a family the models skip, so sources that send once don't pile up.
func TestDropClocks(t *testing.T) {
	d := New(DefaultConfig(), compose(), nil)
	d.clusterLabel = "zone"
	z1 := map[string]string{"__name__": "queue_depth", "host": "h1", "job": "app", "zone": "z1"}
	z3 := map[string]string{"__name__": "queue_depth", "host": "h3", "job": "app", "zone": "z3"}
	z4 := map[string]string{"__name__": "http_request_duration_seconds_bucket", "le": "1", "host": "h4", "job": "app", "zone": "z4"}
	feedAll(d, t0, t0.Add(time.Hour), until(z1, "z1", forever), until(z3, "z3", t0.Add(time.Minute)), until(z4, "z4", t0.Add(time.Minute)))
	if d.clocks["z3"] == nil || d.clocks["z4"] == nil {
		t.Fatalf("clocks %v: want z3's and z4's while their series are new", slices.Collect(maps.Keys(d.clocks)))
	}
	if n := d.MakeRoom(1); n != 1 || d.series[key(z3)] != nil {
		t.Fatalf("limit 1: let go of %d, want z3's series", n)
	}
	if got := slices.Sorted(maps.Keys(d.clocks)); !slices.Equal(got, []string{"z1"}) {
		t.Errorf("clocks %v, want z1's alone", got)
	}
}

// TestLiveChurn: series that each send once and never again, a round of them every 16 minutes, are let go for room as
// the Live steps, so the models hold about max_series, not every round of the last forget_after.
func TestLiveChurn(t *testing.T) {
	l, err := NewLive(LiveOptions{
		Step: time.Minute, Config: DefaultConfig(), Mapping: compose(), Tiers: NewTiers(DefaultRollup(), DefaultRollup(), 10),
		Push: PushOptions{MaxSeries: 100}, ForgetAfter: 24 * time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	steady := []remotewrite.Label{{Name: "__name__", Value: "queue_depth"}, {Name: "host", Value: "steady"}, {Name: "job", Value: "app"}}
	most, evicted := 0, 0
	for m := range 20 * 16 {
		at := t0.Add(time.Duration(m) * time.Minute)
		req := remotewrite.Request{Series: []remotewrite.Series{{Labels: steady, Samples: []remotewrite.Sample{{Value: 1, Timestamp: at.UnixMilli()}}}}}
		if m%16 == 0 {
			for i := range 100 {
				req.Series = append(req.Series, remotewrite.Series{
					Labels:  []remotewrite.Label{{Name: "__name__", Value: "queue_depth"}, {Name: "host", Value: fmt.Sprintf("r%d-%d", m/16, i)}, {Name: "job", Value: "app"}},
					Samples: []remotewrite.Sample{{Value: 1, Timestamp: at.UnixMilli()}},
				})
			}
		}
		b, _ := l.Take(at, req)
		l.Feed(b)
		evicted += l.StepTo(at).Evicted
		most = max(most, len(l.d.series))
	}
	if most > 101 || evicted < 19*90 {
		t.Errorf("20 rounds of 100 new series, max_series 100: at most %d series after a step, %d let go for room; want about 100, the rest let go",
			most, evicted)
	}
}

// TestLiveForgets: a Live lets go of silent series as it steps, every forgetEvery, and not at all without
// ForgetAfter.
func TestLiveForgets(t *testing.T) {
	for _, after := range []time.Duration{0, 30 * time.Minute} {
		l, err := NewLive(LiveOptions{
			Step: time.Minute, Config: DefaultConfig(), Mapping: compose(), Tiers: NewTiers(DefaultRollup(), DefaultRollup(), 10),
			ForgetAfter: after,
		})
		if err != nil {
			t.Fatal(err)
		}
		end := t0.Add(10 * time.Hour)
		h1 := until(gauge("h1"), "h1", forever)
		feedAll(l.d, t0, end, h1, until(gauge("h2"), "h2", end.Add(-40*time.Minute)))
		first := l.StepTo(end).Forgotten
		// h3 sends once, then is silent for 39 minutes of h1's data: let go at the next sweep, not sooner.
		feedAll(l.d, end, end.Add(time.Minute), h1, until(gauge("h3"), "h3", forever))
		feedAll(l.d, end.Add(time.Minute), end.Add(40*time.Minute), h1)
		soon := l.StepTo(end.Add(5 * time.Minute)).Forgotten
		later := l.StepTo(end.Add(forgetEvery)).Forgotten
		want := [3]int{1, 0, 1}
		if after == 0 {
			want = [3]int{}
		}
		if got := [3]int{first, soon, later}; got != want {
			t.Errorf("forget_after %s: let go of %v at the first step, 5 minutes later and %s later; want %v", after, got, forgetEvery, want)
		}
		if gone := l.Forgotten(); len(gone) != want[0]+want[2] {
			t.Errorf("forget_after %s: forgotten %v", after, gone)
		}
	}
}
