package metricml

import (
	"slices"
	"testing"
	"time"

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
	_, _ = d.Checkpoint(true)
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
	_, ended := d.Checkpoint(false)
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

	// One HA cluster sends nothing for 30 hours while the other sends: its series aren't silent.
	d = New(DefaultConfig(), compose(), nil)
	d.clusterLabel = "zone"
	a := map[string]string{"__name__": "queue_depth", "host": "h1", "job": "app", "zone": "z1"}
	b := map[string]string{"__name__": "queue_depth", "host": "h2", "job": "app", "zone": "z2"}
	feedAll(d, t0, end, until(a, "a", forever), until(b, "b", t0.Add(2*time.Hour)))
	if n := d.Forget(24 * time.Hour); n != 0 {
		t.Errorf("let go of %d series of a cluster that sent nothing, want none", n)
	}

	// A series a restart restored, which hasn't sent since, is let go once others have sent long enough after the
	// start, not counting the time before it.
	saved, _ := d.Checkpoint(true)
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
