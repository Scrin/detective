package metricml

import (
	"maps"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/metricml/remotewrite"
)

// rw is a remote_write series with labels as name-value pairs, and samples as value-time pairs.
func rw(labels []string, samples ...remotewrite.Sample) remotewrite.Series {
	s := remotewrite.Series{Samples: samples}
	for i := 0; i+1 < len(labels); i += 2 {
		s.Labels = append(s.Labels, remotewrite.Label{Name: labels[i], Value: labels[i+1]})
	}
	return s
}

func at(t time.Time, v float64) remotewrite.Sample {
	return remotewrite.Sample{Value: v, Timestamp: t.UnixMilli()}
}

func pushOptions(max int) PushOptions {
	return PushOptions{ClusterLabel: "zone", ReplicaLabel: "__replica__", MaxSeries: max}
}

// TestPushTakes: one replica of each cluster is taken, the replica label left out of the series, the other's
// samples counted, and it takes over once the first is silent past the failover; every series, up to MaxSeries;
// samples dated to the step at or after them, in order, duplicates and out-of-order ones and stale markers
// dropped and counted; native histograms and exemplars counted.
func TestPushTakes(t *testing.T) {
	p := newPusher(pushOptions(2), time.Minute, nil)
	now := t0.Add(10 * time.Minute)
	scraped := now.Add(-53 * time.Second) // 00:09:07, read by a range query at 00:10:00
	labels := func(host, replica string) []string {
		return []string{"__name__", "queue_depth", "job", "app", "host", host, "zone", "z1", "__replica__", replica}
	}
	batch, c := p.take(now, remotewrite.Request{Series: []remotewrite.Series{
		rw(labels("h1", "a"), at(scraped, 1)),
		rw(labels("h1", "b"), at(scraped, 1)),
		rw(labels("h2", "a"), at(scraped, 2), at(scraped.Add(10*time.Second), 3), at(scraped.Add(-time.Minute), 4)),
		rw(labels("h3", "a"), at(scraped, 6)),
	}, Histograms: 2, Exemplars: 1})
	want := map[string]int{PushAccepted: 2, PushOtherReplica: 1, PushDuplicate: 1, PushOutOfOrder: 1, PushOverCap: 1, PushUnsupported: 3}
	if !equalCounts(c.Samples, want) || c.Failovers != 0 {
		t.Errorf("counts %+v, want %+v", c, want)
	}
	if len(batch) != 2 || batch[0].Labels["__replica__"] != "" || batch[0].Labels["zone"] != "z1" || len(batch[0].Points) != 1 ||
		!batch[0].Points[0].T.Equal(now) || batch[1].Labels["host"] != "h2" || batch[1].Points[0].V != 2 {
		t.Errorf("batch %+v: want h1 and h2 at %s, without the replica label", batch, now)
	}

	// Replica a goes silent; a minute on, within the failover (90 s), b is still refused, as a replica scraping once
	// a minute may be silent for most of one; then it takes over.
	_, c = p.take(now.Add(time.Minute), remotewrite.Request{Series: []remotewrite.Series{rw(labels("h1", "b"), at(scraped.Add(time.Minute), 1))}})
	if c.Samples[PushOtherReplica] != 1 {
		t.Errorf("within the failover: %+v", c)
	}
	batch, c = p.take(now.Add(2*time.Minute), remotewrite.Request{Series: []remotewrite.Series{
		rw(labels("h1", "b"), at(scraped.Add(time.Minute), 1), remotewrite.Sample{Value: math.Float64frombits(remotewrite.StaleNaN), Timestamp: scraped.Add(2 * time.Minute).UnixMilli()}),
	}})
	if c.Failovers != 1 || c.Samples[PushAccepted] != 1 || c.Samples[PushStale] != 1 || len(batch) != 1 || !batch[0].Points[0].T.Equal(now.Add(time.Minute)) {
		t.Errorf("after the failover: %+v, %+v", c, batch)
	}
	if got := onStep(now, time.Minute); !got.Equal(now) {
		t.Errorf("a sample on a step is that step's: %s", got)
	}
}

// TestPushElectionRestored: a replica an earlier run elected keeps its cluster after a restart though the other
// pushes first, if it pushes within the failover of the cluster's first push, however long the start took; one that
// never comes is taken over from once the failover has passed; and a cluster with no saved replica elects as before.
func TestPushElectionRestored(t *testing.T) {
	labels := func(zone, replica string) []string {
		return []string{"__name__", "queue_depth", "job", "app", "host", "h1", "zone", zone, "__replica__", replica}
	}
	push := func(p *pusher, now time.Time, zone, replica string) PushCounts {
		_, c := p.take(now, remotewrite.Request{Series: []remotewrite.Series{rw(labels(zone, replica), at(now.Add(-2*time.Second), 1))}})
		return c
	}
	saved := newPusher(pushOptions(10), time.Minute, nil)
	start := t0.Add(time.Hour)
	push(saved, start, "z1", "b")
	push(saved, start, "z2", "b")
	elected := saved.electedReplicas()
	if !maps.Equal(elected, map[string]string{"z1": "b", "z2": "b"}) {
		t.Fatalf("elected %v, want b in both zones", elected)
	}

	// The next run's first pushes come 20 minutes after it restored the election, as after a long start.
	p := newPusher(pushOptions(10), time.Minute, nil)
	p.restoreElected(elected)
	first := start.Add(20 * time.Minute)
	if c := push(p, first, "z1", "a"); c.Samples[PushOtherReplica] != 1 {
		t.Errorf("z1's first push, from a: %+v; want it refused for the saved b", c)
	}
	if c := push(p, first.Add(10*time.Second), "z1", "b"); c.Samples[PushAccepted] != 1 {
		t.Errorf("z1's saved b, 10 s after a: %+v; want it taken", c)
	}
	push(p, first.Add(70*time.Second), "z1", "b")
	if c := push(p, first.Add(2*time.Minute), "z1", "a"); c.Samples[PushOtherReplica] != 1 || c.Failovers != 0 {
		t.Errorf("z1's a, with b pushing: %+v; want it refused", c)
	}

	// z2's b never comes: a is refused within the failover of its first push, then takes over.
	push(p, first, "z2", "a")
	if c := push(p, first.Add(time.Minute), "z2", "a"); c.Samples[PushOtherReplica] != 1 {
		t.Errorf("z2's a within the failover: %+v; want it refused", c)
	}
	if c := push(p, first.Add(2*time.Minute), "z2", "a"); c.Failovers != 1 || c.Samples[PushAccepted] != 1 {
		t.Errorf("z2's a past the failover: %+v; want it taking over", c)
	}

	// A zone the earlier run didn't know elects its first replica at once.
	if c := push(p, first, "z3", "a"); c.Samples[PushAccepted] != 1 {
		t.Errorf("z3's first push: %+v; want it taken", c)
	}
	if got := p.electedReplicas(); !maps.Equal(got, map[string]string{"z1": "b", "z2": "a", "z3": "a"}) {
		t.Errorf("elected %v", got)
	}
}

// TestPushPairsHalves: a _sum and its _count of a step, in different requests, go to the models together, as one
// mean; a half whose other never comes is taken as a counter, as a range query's lone half is; one whose mean has had
// both before is dropped once it's waited two steps.
func TestPushPairsHalves(t *testing.T) {
	l, err := NewLive(LiveOptions{Step: time.Minute, Config: DefaultConfig(), Mapping: compose(), Tiers: NewTiers(DefaultRollup(), DefaultRollup(), 10)})
	if err != nil {
		t.Fatal(err)
	}
	series := func(name string) []string { return []string{"__name__", name, "job", "app", "host", "h1"} }
	now := t0.Add(time.Hour)
	b, _ := l.Take(now, remotewrite.Request{Series: []remotewrite.Series{rw(series("req_seconds_sum"), at(now, 3)), rw(series("jobs_sum"), at(now, 7))}})
	if len(b) != 0 {
		t.Fatalf("a half on its own went ahead: %+v", b)
	}
	b, _ = l.Take(now.Add(2*time.Second), remotewrite.Request{Series: []remotewrite.Series{rw(series("req_seconds_count"), at(now, 2))}})
	l.Feed(b)
	if len(b) != 2 || l.d.series[`req_seconds,host=h1,job=app`] == nil || l.d.series[`req_seconds,host=h1,job=app`].kind != KindMean {
		t.Fatalf("batch %+v, series %v: want the halves together, as one mean", b, slices.Collect(maps.Keys(l.d.series)))
	}
	// Two steps on: the lone jobs_sum goes as a counter; a req_seconds_sum without its count is dropped.
	_, _ = l.Take(now.Add(time.Minute), remotewrite.Request{Series: []remotewrite.Series{rw(series("req_seconds_sum"), at(now.Add(time.Minute), 4))}})
	b, c := l.LetGo(now.Add(3 * time.Minute))
	l.Feed(b)
	if len(b) != 1 || b[0].Labels["__name__"] != "jobs_sum" || l.d.series[`jobs_sum,host=h1,job=app`] == nil || c.Samples[PushUnpaired] != 1 {
		t.Errorf("let go %+v, %+v: want the lone jobs_sum, and the unpaired half counted", b, c)
	}
}

// TestPushMatchesPull: after the same history, samples pushed at their scrape times, from two replicas of which one is
// taken and the other takes over midway (losing the step within the failover, as the store's HA deduplication would),
// give the same signals as the same samples read from the store each evaluation, and the wall shows them between
// evaluations.
func TestPushMatchesPull(t *testing.T) {
	fault := t0.Add(56 * time.Hour)
	src := world{fault: fault}
	live := func(push PushOptions) *Live {
		open := DefaultRollup()
		open.EscapeAfter, open.EscapeRatio, open.Hold = 30*time.Minute, 2, 5*time.Minute
		l, err := NewLive(LiveOptions{Step: time.Minute, Config: DefaultConfig(), Mapping: compose(), Tiers: NewTiers(DefaultRollup(), open, 10), Push: push})
		if err != nil {
			t.Fatal(err)
		}
		if err := l.FeedHistory(t.Context(), src, []string{`{job="app"}`}, t0, fault.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		return l
	}
	pulled, pushed := live(PushOptions{}), live(PushOptions{ClusterLabel: "zone", ReplicaLabel: "__replica__"})
	var pullSignals, pushSignals []detect.Signal
	lit, failovers := false, 0
	for step := fault.Add(-time.Hour + time.Minute); !step.After(fault.Add(4 * time.Hour)); step = step.Add(time.Minute) {
		res := pull(t, pulled, src, `{job="app"}`, step)
		pullSignals = append(pullSignals, res.Opened...)
		pullSignals = append(pullSignals, res.Closed...)

		// Scraped 53 seconds before the step that reads it; replica a until two hours in, b after.
		scraped := step.Add(-53 * time.Second)
		var req remotewrite.Request
		for _, h := range []string{"h1", "h2"} {
			v := daily(h, step)
			if h == "h1" && !step.Before(fault) && step.Before(fault.Add(2*time.Hour)) {
				v += 150
			}
			for _, r := range []string{"a", "b"} {
				if r == "a" && step.After(fault.Add(time.Hour)) {
					continue
				}
				// No zone: the history's series have none, and the cluster is then "".
				req.Series = append(req.Series, rw([]string{"__name__", "queue_depth", "host", h, "job", "app", "__replica__", r}, at(scraped, v)))
			}
		}
		b, c := pushed.Take(scraped.Add(2*time.Second), req)
		failovers += c.Failovers
		pushed.Feed(b)
		if step.Equal(fault.Add(10 * time.Minute)) {
			// Between evaluations, the wall shows the fault as the samples came.
			w := pushed.d.Wall(scraped.Add(3*time.Second), Display{}, -1, nil)
			lit = w.Frame.Pixels[0]&0xf >= StateKMeans
		}
		res = pushed.StepTo(step)
		pushSignals = append(pushSignals, res.Opened...)
		pushSignals = append(pushSignals, res.Closed...)
	}
	if len(pullSignals) == 0 || len(pullSignals) != len(pushSignals) {
		t.Fatalf("pulled %d signals, pushed %d", len(pullSignals), len(pushSignals))
	}
	for i := range pullSignals {
		a, b := pullSignals[i], pushSignals[i]
		if a.ID != b.ID || !a.Start.Equal(b.Start) || !a.End.Equal(b.End) || a.JoinOnly != b.JoinOnly {
			t.Errorf("signal %d: pulled %s %s–%s, pushed %s %s–%s", i, a.ID, a.Start, a.End, b.ID, b.Start, b.End)
		}
	}
	if pt, pu := pulled.Totals(), pushed.Totals(); pt.Series != pu.Series || pt.Models != pu.Models {
		t.Errorf("totals pulled %+v, pushed %+v", pt, pu)
	}
	if !lit {
		t.Error("the wall didn't show the fault between evaluations")
	}
	if failovers != 1 {
		t.Errorf("%d failovers, want 1: b taking over once a is silent past the failover", failovers)
	}
}

func equalCounts(got, want map[string]int) bool {
	for k, v := range want {
		if got[k] != v {
			return false
		}
	}
	for k, v := range got {
		if want[k] != v {
			return false
		}
	}
	return true
}

// TestPushIdentity: a series is known by its labels whatever order they come in; one over MaxSeries stays refused
// without counting against it; a series silent past forget is forgotten, freeing its place.
func TestPushIdentity(t *testing.T) {
	p := newPusher(pushOptions(1), time.Minute, nil)
	now := t0.Add(time.Hour)
	sorted := []string{"__name__", "queue_depth", "host", "h1", "job", "app"}
	shuffled := []string{"job", "app", "host", "h1", "__name__", "queue_depth"}
	other := []string{"__name__", "queue_depth", "host", "h1", "job", "web"}
	_, c := p.take(now, remotewrite.Request{Series: []remotewrite.Series{rw(sorted, at(now, 1)), rw(other, at(now, 1))}})
	if c.Samples[PushAccepted] != 1 || c.Samples[PushOverCap] != 1 || p.taken != 1 {
		t.Fatalf("counts %+v, %d taken: want h1 of app taken, web's refused over the cap and not counted", c, p.taken)
	}
	batch, c := p.take(now.Add(10*time.Second), remotewrite.Request{Series: []remotewrite.Series{
		rw(shuffled, at(now, 2), at(now.Add(time.Minute), 3)), rw(other, at(now.Add(time.Minute), 1)),
	}})
	if c.Samples[PushDuplicate] != 1 || c.Samples[PushAccepted] != 1 || c.Samples[PushOverCap] != 1 ||
		len(batch) != 1 || batch[0].Points[0].V != 3 {
		t.Fatalf("labels in another order: %+v, batch %+v; want the same series, its step again a duplicate", c, batch)
	}
	// Silent past forget, it's forgotten: another series takes its place under the cap of 1.
	later := now.Add(forget + 2*time.Minute)
	h2 := []string{"__name__", "queue_depth", "host", "h2", "job", "app"}
	_, c = p.take(later, remotewrite.Request{Series: []remotewrite.Series{rw(h2, at(later, 1))}})
	if c.Samples[PushAccepted] != 1 || p.taken != 1 {
		t.Errorf("after forget: %+v, %d taken; want h2 in h1's place", c, p.taken)
	}
}
