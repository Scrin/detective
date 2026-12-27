package correlate_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
)

var t0 = time.Date(2026, 11, 2, 10, 0, 0, 0, time.UTC)

func ent(scope, group, workload string) inventory.Entity {
	e := inventory.Entity{}
	if scope != "" {
		e.Scope = inventory.Ref{Label: "host", Value: scope}
	}
	if group != "" {
		e.Group = inventory.Ref{Label: "compose_project", Value: group}
	}
	if workload != "" {
		e.Workload = inventory.Ref{Label: "container_name", Value: workload}
	}
	return e
}

func sig(id string, e inventory.Entity, start time.Time, dur time.Duration) (opened, closed detect.Signal) {
	s := detect.Signal{ID: id, Detector: "deviation", Name: id, Entity: e, Start: start, Summary: id, Score: 7}
	c := s
	c.End = start.Add(dur)
	return s, c
}

// feed runs the correlator over signals minute by minute, as the live loop would.
func feed(c *correlate.Correlator, from, to time.Time, opened, closed []detect.Signal, changes []detect.Change) (all []correlate.Candidate) {
	for t := from; !t.After(to); t = t.Add(time.Minute) {
		var res detect.Result
		for _, s := range opened {
			if s.Start.After(t.Add(-time.Minute)) && !s.Start.After(t) {
				res.Opened = append(res.Opened, s)
			}
		}
		for _, s := range closed {
			if s.End.After(t.Add(-time.Minute)) && !s.End.After(t) {
				res.Closed = append(res.Closed, s)
			}
		}
		for _, ch := range changes {
			if ch.At.After(t.Add(-time.Minute)) && !ch.At.After(t) {
				res.Changes = append(res.Changes, ch)
			}
		}
		_, done, _ := c.Update(res, t)
		all = append(all, done...)
	}
	return all
}

func TestGrouping(t *testing.T) {
	// The api container and its trace service share a workload name; the host's CPU links to everything on the
	// host; the cache on the same host but another project only joins because of the host-level signal.
	o1, c1 := sig("api_cpu", ent("web1", "shop", "api"), t0, 20*time.Minute)
	o2, c2 := sig("api_latency", inventory.Entity{Workload: inventory.Ref{Label: "service", Value: "api"}}, t0.Add(2*time.Minute), 15*time.Minute)
	o3, c3 := sig("cache_mem", ent("web1", "cache", "redis"), t0.Add(3*time.Minute), 10*time.Minute)
	o4, c4 := sig("host_cpu", inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "web1"}, Group: inventory.Ref{Label: "job", Value: "node"}}, t0.Add(5*time.Minute), 10*time.Minute)
	o5, c5 := sig("other_host", ent("web2", "shop", "worker"), t0.Add(4*time.Minute), 10*time.Minute)
	restart := detect.Change{At: t0.Add(-time.Hour), Kind: detect.ChangeRestart, Name: "process_start", Entity: ent("web1", "shop", "api")}
	old := detect.Change{At: t0.Add(-3 * time.Hour), Kind: detect.ChangeRestart, Name: "process_start", Entity: ent("web1", "shop", "api")}

	c := correlate.New(time.UTC)
	got := feed(c, t0.Add(-4*time.Hour), t0.Add(2*time.Hour),
		[]detect.Signal{o1, o2, o3, o4, o5}, []detect.Signal{c1, c2, c3, c4, c5}, []detect.Change{old, restart})
	if len(got) != 2 {
		t.Fatalf("got %d candidates, want 2: %+v", len(got), got)
	}
	main, other := got[0], got[1]
	if len(main.Signals) != 4 {
		main, other = other, main
	}
	if len(main.Signals) != 4 || len(other.Signals) != 1 || other.Signals[0].ID != "other_host" {
		t.Fatalf("grouping wrong: %d and %d signals", len(main.Signals), len(other.Signals))
	}
	if len(main.Changes) != 1 || !main.Changes[0].At.Equal(restart.At) {
		t.Errorf("changes = %+v, want only the restart within the window", main.Changes)
	}
	if !main.Start.Equal(t0) || !main.End.Equal(t0.Add(20*time.Minute)) {
		t.Errorf("candidate %s → %s", main.Start, main.End)
	}
}

func TestLinger(t *testing.T) {
	e := ent("web1", "shop", "api")
	o1, c1 := sig("a", e, t0, 5*time.Minute)
	o2, c2 := sig("b", e, t0.Add(25*time.Minute), 5*time.Minute) // within Linger of the first ending
	o3, c3 := sig("c", e, t0.Add(80*time.Minute), 5*time.Minute) // well after
	c := correlate.New(time.UTC)
	got := feed(c, t0, t0.Add(3*time.Hour), []detect.Signal{o1, o2, o3}, []detect.Signal{c1, c2, c3}, nil)
	if len(got) != 2 || len(got[0].Signals) != 2 || len(got[1].Signals) != 1 {
		t.Fatalf("got %+v", got)
	}
}

func TestRecurrence(t *testing.T) {
	e := ent("web1", "backup", "restic")
	c := correlate.New(time.UTC)
	var all []correlate.Candidate
	for d := range 4 {
		start := t0.AddDate(0, 0, d).Add(time.Duration(d*7) * time.Minute) // drifts a little each day
		o, cl := sig("io", e, start, 20*time.Minute)
		all = append(all, feed(c, start.Add(-time.Minute), start.Add(time.Hour), []detect.Signal{o}, []detect.Signal{cl}, nil)...)
	}
	if len(all) != 4 {
		t.Fatalf("got %d candidates", len(all))
	}
	if n := len(all[3].Recurrence); n != 3 {
		t.Errorf("fourth night recurrence = %d, want 3", n)
	}
	if len(all[0].Recurrence) != 0 || all[0].Fingerprint != all[3].Fingerprint {
		t.Errorf("first = %+v, fingerprints %q %q", all[0].Recurrence, all[0].Fingerprint, all[3].Fingerprint)
	}
}

func TestMergeAndPrimary(t *testing.T) {
	o1, c1 := sig("x", ent("web1", "a", "x"), t0, 30*time.Minute)
	o2, c2 := sig("y", ent("web1", "b", "y"), t0.Add(time.Minute), 30*time.Minute)
	disk := detect.Signal{
		ID: "disk", Detector: "saturation", Name: "node_disk_space", Entity: inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "web1"}},
		Start: t0.Add(5 * time.Minute), Summary: "disk filling", Critical: true, Score: 3,
	}
	diskEnd := disk
	diskEnd.End = t0.Add(40 * time.Minute)
	c := correlate.New(time.UTC)
	got := feed(c, t0, t0.Add(2*time.Hour), []detect.Signal{o1, o2, disk}, []detect.Signal{c1, c2, diskEnd}, nil)
	if len(got) != 1 || len(got[0].Signals) != 3 {
		t.Fatalf("got %+v", got)
	}
	if p := got[0].Primary(); p.ID != "disk" || !got[0].Critical || got[0].Title != "disk filling (+2 related)" {
		t.Errorf("primary = %s, critical = %v, title = %q", p.ID, got[0].Critical, got[0].Title)
	}
}

func TestWave(t *testing.T) {
	// A deploy recreates containers in two projects on one host, and a config change removes a probe job's
	// targets on two hosts: two waves, two candidates.
	var opened, closed []detect.Signal
	for i, e := range []inventory.Entity{ent("web1", "db", "postgres"), ent("web1", "cache", "redis"), ent("web1", "shop", "api")} {
		o, c := sig("gone", e, t0.Add(time.Duration(i)*time.Minute), time.Hour)
		o.Detector, c.Detector, o.ID, c.ID = "absence", "absence", e.String(), e.String()
		opened, closed = append(opened, o), append(closed, c)
	}
	for _, host := range []string{"web2", "web3"} {
		e := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: host}, Group: inventory.Ref{Label: "job", Value: "dns-checks"}}
		o, c := sig("target_gone", e, t0.Add(3*time.Hour), time.Hour)
		o.ID, c.ID = host, host
		opened, closed = append(opened, o), append(closed, c)
	}
	got := feed(correlate.New(time.UTC), t0, t0.Add(6*time.Hour), opened, closed, nil)
	if len(got) != 2 || len(got[0].Signals) != 3 || len(got[1].Signals) != 2 {
		t.Fatalf("got %d candidates: %+v", len(got), got)
	}
}

func TestLongOutageDoesNotSwallowItsHost(t *testing.T) {
	host := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "web1"}, Group: inventory.Ref{Label: "job", Value: "node"}}
	o1, c1 := sig("target_down", host, t0, 10*time.Hour)
	o2, c2 := sig("api_cpu", ent("web1", "shop", "api"), t0.Add(3*time.Hour), 20*time.Minute)
	o3, c3 := sig("disk_io", host, t0.Add(10*time.Minute), 20*time.Minute)
	got := feed(correlate.New(time.UTC), t0, t0.Add(12*time.Hour), []detect.Signal{o1, o2, o3}, []detect.Signal{c1, c2, c3}, nil)
	if len(got) != 2 {
		t.Fatalf("got %d candidates, want the outage (with the I/O signal that started with it) and the later CPU: %+v", len(got), got)
	}
}

// A long signal keeps its candidate open, but only live members draw new signals: the database's error long after
// it ended is a new candidate, not part of the memory problem that happened to start alongside it.
func TestOnlyLiveSignalsDrawNewOnes(t *testing.T) {
	o1, c1 := sig("cache_memory", ent("db1", "shop", "cache"), t0, 20*time.Hour)
	o2, c2 := sig("db_errors", ent("db1", "shop", "db"), t0.Add(5*time.Minute), 30*time.Minute)
	o3, c3 := sig("db_errors_again", ent("db1", "shop", "db"), t0.Add(6*time.Hour), 30*time.Minute)
	got := feed(correlate.New(time.UTC), t0, t0.Add(22*time.Hour), []detect.Signal{o1, o2, o3}, []detect.Signal{c1, c2, c3}, nil)
	if len(got) != 2 || len(got[0].Signals)+len(got[1].Signals) != 3 {
		t.Fatalf("got %d candidates, want the memory problem with the first errors, and the later errors alone: %+v", len(got), got)
	}
}

// When a signal links two open candidates, the newer is folded into the older and reported, so whoever showed it can
// take it down. One that opened and was folded within the same update was never shown, and isn't reported.
func TestMergeIsReported(t *testing.T) {
	x, _ := sig("x", ent("web1", "a", "x"), t0, time.Hour)
	y, _ := sig("y", ent("web1", "b", "y"), t0.Add(time.Minute), time.Hour)
	disk := detect.Signal{
		ID: "disk", Detector: "saturation", Name: "node_disk_space", Entity: inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "web1"}},
		Start: t0.Add(5 * time.Minute),
	}
	c := correlate.New(time.UTC)
	first, _, _ := c.Update(detect.Result{Opened: []detect.Signal{x}}, t0)
	second, _, _ := c.Update(detect.Result{Opened: []detect.Signal{y}}, t0.Add(time.Minute))
	opened, _, merged := c.Update(detect.Result{Opened: []detect.Signal{disk}}, t0.Add(5*time.Minute))
	if len(first) != 1 || len(second) != 1 || len(opened) != 0 {
		t.Fatalf("opened %d, %d, then %d candidates, want 1, 1, 0", len(first), len(second), len(opened))
	}
	if len(merged) != 1 || merged[0].ID != second[0].ID || merged[0].Into != first[0].ID {
		t.Errorf("merged = %+v, want %s into %s", merged, second[0].ID, first[0].ID)
	}

	c = correlate.New(time.UTC)
	c.Update(detect.Result{Opened: []detect.Signal{x}}, t0)
	opened, _, merged = c.Update(detect.Result{Opened: []detect.Signal{y, disk}}, t0.Add(5*time.Minute))
	if len(opened) != 0 || len(merged) != 0 || len(c.Open()) != 1 || len(c.Open()[0].Signals) != 3 {
		t.Errorf("opened %+v, merged %+v, open %+v; want one candidate with all three, reported as neither", opened, merged, c.Open())
	}
}

// TestRelated checks which fingerprints count as the same problem: the same signal on the same series by any
// detector, and the same log template whether new or above its usual rate; never another signal or series.
func TestRelated(t *testing.T) {
	for _, tc := range []struct {
		fp   string
		want []string
	}{
		{"shift/span_latency/service=checkout", []string{
			"shift/span_latency/service=checkout", "deviation/span_latency/service=checkout", "saturation/span_latency/service=checkout",
			"absence/span_latency/service=checkout", "restart/span_latency/service=checkout", "health/span_latency/service=checkout",
		}},
		{"template/rate/41/host=db1.example.com/container_name=postgres", []string{
			"template/rate/41/host=db1.example.com/container_name=postgres", "template/new/41/host=db1.example.com/container_name=postgres",
		}},
		{"signature/oom_kill/host=db1.example.com", []string{"signature/oom_kill/host=db1.example.com"}},
		{"template/odd/41/host=db1.example.com", []string{"template/odd/41/host=db1.example.com"}},
		{"custom", []string{"custom"}},
	} {
		if got := correlate.Related(tc.fp); !slices.Equal(got, tc.want) {
			t.Errorf("Related(%q) = %q, want %q", tc.fp, got, tc.want)
		}
	}
	if d := correlate.Detector("shift/span_latency/service=checkout"); d != "shift" {
		t.Errorf("Detector = %q", d)
	}
}

// TestResume restarts with three candidates the earlier run left open: a host's memory, still high at the stop, which
// a detector finds again two minutes after the restart; a disk filling on the same host, whose signal doesn't come
// back; and a log burst that had already ended. The memory continues as one candidate, though a host-level signal
// joins only signals that start near it; the disk ends at the stop, and the burst where it went quiet.
func TestResume(t *testing.T) {
	host := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "db1"}, Group: inventory.Ref{Label: "job", Value: "node"}}
	stopped := t0.Add(3 * time.Hour)
	memory, _ := sig("host_memory", host, t0, 0)
	disk, _ := sig("host_disk", host, t0.Add(time.Hour), 0)
	_, burst := sig("api_logs", ent("db1", "shop", "api"), t0.Add(2*time.Hour), 20*time.Minute)
	left := []correlate.Candidate{
		{ID: "memory", Fingerprint: "memory", Start: t0, LastActive: t0, Signals: []detect.Signal{memory}},
		{ID: "disk", Fingerprint: "disk", Start: disk.Start, LastActive: disk.Start, Signals: []detect.Signal{disk}},
		{ID: "burst", Fingerprint: "burst", Start: burst.Start, LastActive: burst.End, Signals: []detect.Signal{burst}},
	}
	c := correlate.New(time.UTC)
	c.Resume(left, stopped, nil)
	again, closed := sig("host_memory", host, stopped.Add(2*time.Minute), time.Hour)
	got := feed(c, stopped.Add(time.Minute), stopped.Add(3*time.Hour), []detect.Signal{again}, []detect.Signal{closed}, nil)
	byID := map[string]correlate.Candidate{}
	for _, cand := range got {
		byID[cand.ID] = cand
	}
	if m := byID["memory"]; len(m.Signals) != 2 || !m.Signals[0].End.Equal(stopped) || !m.End.Equal(closed.End) || m.Title != "host_memory" {
		t.Errorf("memory: %+v", m)
	}
	if d := byID["disk"]; !d.End.Equal(stopped) || len(d.Signals) != 1 {
		t.Errorf("disk: %+v, want it ended at the stop %v", d, stopped)
	}
	if b := byID["burst"]; !b.End.Equal(burst.End) {
		t.Errorf("burst ends at %v, want where it went quiet %v", b.End, burst.End)
	}
	if len(got) != 3 || len(c.Open()) != 0 {
		t.Errorf("closed %d, open %+v", len(got), c.Open())
	}

	// The restart joins only the same signal: the host's CPU after it is a candidate of its own.
	c = correlate.New(time.UTC)
	c.Resume(left[1:2], stopped, nil)
	cpu, _ := sig("host_cpu", host, stopped.Add(2*time.Minute), 0)
	got = feed(c, stopped.Add(time.Minute), stopped.Add(time.Hour), []detect.Signal{cpu}, nil, nil)
	if len(got) != 1 || got[0].ID != "disk" || len(got[0].Signals) != 1 || len(c.Open()) != 1 || c.Open()[0].Signals[0].ID != "host_cpu" {
		t.Errorf("closed %+v, open %+v", got, c.Open())
	}

	// A signal the engine took over from the earlier run stays open: its candidate doesn't end while it goes on,
	// and its signal closes when the engine closes it.
	c = correlate.New(time.UTC)
	c.Resume(left[:1], stopped, []detect.Signal{memory})
	_, memoryEnds := sig("host_memory", host, t0, stopped.Add(time.Hour).Sub(t0))
	if got := feed(c, stopped.Add(time.Minute), stopped.Add(50*time.Minute), nil, nil, nil); len(got) != 0 || !c.Open()[0].Signals[0].Active() {
		t.Fatalf("an open signal's candidate ended: %+v", got)
	}
	got = feed(c, stopped.Add(51*time.Minute), stopped.Add(2*time.Hour), nil, []detect.Signal{memoryEnds}, nil)
	if len(got) != 1 || len(got[0].Signals) != 1 || !got[0].End.Equal(memoryEnds.End) {
		t.Errorf("after the engine closed it: %+v", got)
	}

	// After a stop longer than Linger, nothing continues, and the candidates end at the stop.
	c = correlate.New(time.UTC)
	c.Resume(left[:1], stopped, nil)
	late, _ := sig("host_memory", host, stopped.Add(correlate.Linger+time.Minute), 0)
	got = feed(c, late.Start, late.Start, []detect.Signal{late}, nil, nil)
	if len(got) != 1 || !got[0].End.Equal(stopped) || len(c.Open()) != 1 || c.Open()[0].ID == "memory" {
		t.Errorf("after a long stop: ended %+v, open %+v", got, c.Open())
	}
}

// TestJoinReasons names why each signal joined, for metrics.
func TestJoinReasons(t *testing.T) {
	api, _ := sig("api_cpu", ent("web1", "shop", "api"), t0, time.Hour)
	latency, _ := sig("api_latency", inventory.Entity{Workload: inventory.Ref{Label: "service", Value: "api"}}, t0.Add(time.Minute), time.Hour)
	host, _ := sig("host_cpu", inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "web1"}}, t0.Add(2*time.Minute), time.Hour)
	c := correlate.New(time.UTC)
	c.Update(detect.Result{Opened: []detect.Signal{api}}, t0)
	var reasons []string
	for i, s := range []detect.Signal{latency, host} {
		c.Update(detect.Result{Opened: []detect.Signal{s}}, t0.Add(time.Duration(i+1)*time.Minute))
		for _, j := range c.Joins() {
			reasons = append(reasons, j.Reason)
		}
	}
	if want := []string{correlate.LinkSameWorkload, correlate.LinkHostLevel}; !slices.Equal(reasons, want) {
		t.Errorf("reasons %q, want %q", reasons, want)
	}
}

// TestHostWindow: a signal related to a candidate only by its host joins within HostWindow, not later in JoinWindow;
// one of the candidate's group still joins anywhere in JoinWindow; and a change on the host still attaches.
func TestHostWindow(t *testing.T) {
	node := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "web1"}, Group: inventory.Ref{Label: "job", Value: "node"}}
	api, _ := sig("api_errors", ent("web1", "shop", "api"), t0, time.Hour)
	reboot := detect.Change{At: t0.Add(-time.Hour), Kind: detect.ChangeRestart, Name: "boot", Entity: node}
	for _, tc := range []struct {
		name  string
		s     detect.Signal
		joins bool
	}{
		{"the host's CPU 8 minutes in", detect.Signal{ID: "host_cpu", Detector: "deviation", Name: "host_cpu", Entity: node, Start: t0.Add(8 * time.Minute)}, true},
		{"the host's disk 15 minutes in", detect.Signal{ID: "host_disk", Detector: "deviation", Name: "host_disk", Entity: node, Start: t0.Add(15 * time.Minute)}, false},
		{"the shop's db 15 minutes in", detect.Signal{ID: "db_latency", Detector: "deviation", Name: "db_latency", Entity: ent("web1", "shop", "db"), Start: t0.Add(15 * time.Minute)}, true},
	} {
		c := correlate.New(time.UTC)
		c.Update(detect.Result{Opened: []detect.Signal{api}, Changes: []detect.Change{reboot}}, t0)
		opened, _, _ := c.Update(detect.Result{Opened: []detect.Signal{tc.s}}, tc.s.Start)
		if joined := len(opened) == 0; joined != tc.joins {
			t.Errorf("%s: joined %v, want %v", tc.name, joined, tc.joins)
		}
		if open := c.Open(); len(open[0].Changes) != 1 {
			t.Errorf("%s: the api's candidate has changes %+v, want the host's reboot", tc.name, open[0].Changes)
		}
	}
}

// TestAlertOnTheSameEntity: an alert joins the candidate open on exactly its entity however long after it started,
// and a signal joins an alert's candidate so too; another signal on that host, or the alert on a neighbour, still joins
// only when they start together.
func TestAlertOnTheSameEntity(t *testing.T) {
	host := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "web1"}}
	disk := detect.Signal{ID: "disk", Detector: "saturation", Name: "disk", Entity: host, Start: t0}
	later := t0.Add(19 * time.Hour)
	for _, tc := range []struct {
		name        string
		first, then detect.Signal
		joins       bool
	}{
		{"an alert on the host, 19 hours on", disk, detect.Signal{ID: "alert/DiskFull/x", Detector: "alert", Name: "DiskFull", Entity: host, Start: later}, true},
		{
			"the disk, 19 hours after an alert",
			detect.Signal{ID: "alert/HostSlow/x", Detector: "alert", Name: "HostSlow", Entity: host, Start: t0},
			detect.Signal{ID: "disk", Detector: "saturation", Name: "disk", Entity: host, Start: later},
			true,
		},
		{"another signal on the host, 19 hours on", disk, detect.Signal{ID: "cpu", Detector: "deviation", Name: "cpu", Entity: host, Start: later}, false},
		{"an alert on a container of the host, 19 hours on", disk, detect.Signal{ID: "alert/Down/x", Detector: "alert", Name: "Down", Entity: ent("web1", "shop", "api"), Start: later}, false},
	} {
		c := correlate.New(time.UTC)
		c.Update(detect.Result{Opened: []detect.Signal{tc.first}}, tc.first.Start)
		c.Refresh([]detect.Signal{tc.first})
		opened, _, _ := c.Update(detect.Result{Opened: []detect.Signal{tc.then}}, tc.then.Start)
		if joined := len(opened) == 0; joined != tc.joins {
			t.Errorf("%s: joined %v, want %v", tc.name, joined, tc.joins)
		}
	}
}

// TestJoinOnly: a signal that only joins opens no candidate on its own; it waits while it's live, and joins one that
// opens on its workload, or one already open there; it doesn't keep a candidate open; and sent again without the
// flag, it opens a candidate.
func TestJoinOnly(t *testing.T) {
	db := ent("h1", "app", "db")
	ml := detect.Signal{ID: "metricml/x/db", Detector: "metricml", Name: "x", Entity: db, Start: t0, Summary: "x", JoinOnly: true}

	c := correlate.New(time.UTC)
	if opened, _, _ := c.Update(detect.Result{Opened: []detect.Signal{ml}}, t0); len(opened) != 0 {
		t.Fatalf("a join-only signal opened %+v", opened)
	}
	dev, devEnd := sig("deviation/db", db, t0.Add(10*time.Minute), 5*time.Minute)
	opened, _, _ := c.Update(detect.Result{Opened: []detect.Signal{dev}}, dev.Start)
	if len(opened) != 1 || len(opened[0].Signals) != 2 || opened[0].Primary().ID != dev.ID {
		t.Fatalf("a candidate on its workload: %+v, want it with the waiting signal, not about it", opened)
	}
	// The deviation ends; the join-only signal goes on, but doesn't keep the candidate open past Linger.
	var closed []correlate.Candidate
	for at := devEnd.End; !at.After(devEnd.End.Add(correlate.Linger + time.Minute)); at = at.Add(time.Minute) {
		res := detect.Result{}
		if at.Equal(devEnd.End) {
			res.Closed = []detect.Signal{devEnd}
		}
		_, done, _ := c.Update(res, at)
		closed = append(closed, done...)
	}
	if len(closed) != 1 {
		t.Fatalf("closed %d candidates, want the one, though its join-only signal is still active", len(closed))
	}

	// Sent again without the flag, it opens a candidate of its own.
	promoted := ml
	promoted.JoinOnly = false
	if opened, _, _ := c.Update(detect.Result{Opened: []detect.Signal{promoted}}, t0.Add(time.Hour)); len(opened) != 1 || opened[0].Primary().ID != ml.ID {
		t.Errorf("promoted: %+v, want a candidate of its own", opened)
	}

	// A join-only signal on a workload with an open candidate joins it; sent again, it replaces itself.
	c = correlate.New(time.UTC)
	c.Update(detect.Result{Opened: []detect.Signal{dev}}, dev.Start)
	later := ml
	later.Start = dev.Start.Add(time.Minute)
	c.Update(detect.Result{Opened: []detect.Signal{later}}, later.Start)
	again := later
	again.JoinOnly = false
	opened, _, _ = c.Update(detect.Result{Opened: []detect.Signal{again}}, later.Start.Add(time.Minute))
	open := c.Open()
	if len(opened) != 0 || len(open) != 1 || len(open[0].Signals) != 2 || open[0].Signals[1].JoinOnly {
		t.Errorf("joined, then sent again: opened %+v, open %+v; want one candidate holding it once, no longer join-only", opened, open)
	}
}

// TestRole: the part a detector's signals played in a candidate. A join-only signal that waited for the candidate
// joined it, though it started first; a promoted one that opened it led, once another detector's joined; alone, it's
// all the candidate has.
func TestRole(t *testing.T) {
	db := ent("h1", "app", "db")
	ml := detect.Signal{ID: "metricml/x/db", Detector: "metricml", Name: "x", Entity: db, Start: t0, Summary: "x", JoinOnly: true}
	dev, _ := sig("deviation/db", db, t0.Add(10*time.Minute), 5*time.Minute)

	c := correlate.New(time.UTC)
	c.Update(detect.Result{Opened: []detect.Signal{ml}}, t0)
	opened, _, _ := c.Update(detect.Result{Opened: []detect.Signal{dev}}, dev.Start)
	if len(opened) != 1 || opened[0].Role("metricml") != correlate.RoleJoined || opened[0].Role("deviation") != correlate.RoleLed {
		t.Errorf("a waiting signal taken by another's candidate: roles %q and %q, want joined and led",
			opened[0].Role("metricml"), opened[0].Role("deviation"))
	}

	c = correlate.New(time.UTC)
	promoted := ml
	promoted.JoinOnly = false
	opened, _, _ = c.Update(detect.Result{Opened: []detect.Signal{promoted}}, t0)
	if len(opened) != 1 || opened[0].Role("metricml") != correlate.RoleAlone || opened[0].Role("deviation") != "" {
		t.Fatalf("a promoted signal's own candidate: %+v, want it alone", opened)
	}
	c.Update(detect.Result{Opened: []detect.Signal{dev}}, dev.Start)
	if open := c.Open(); len(open) != 1 || open[0].Role("metricml") != correlate.RoleLed || open[0].Role("deviation") != correlate.RoleJoined {
		t.Errorf("then another detector's signal joined: roles %q and %q, want led and joined", open[0].Role("metricml"), open[0].Role("deviation"))
	}
}

// TestJoinOnlyDoesNotBridge: a signal that only joined a candidate is evidence, not a bridge: a signal linked to the
// candidate only through it opens a candidate of its own, and the refusal is reported; a later occurrence of the
// join-only signal itself still joins.
func TestJoinOnlyDoesNotBridge(t *testing.T) {
	api, _ := sig("deviation/api", ent("h1", "app", "api"), t0, time.Hour)
	ml := detect.Signal{ID: "metricml/x/db", Detector: "metricml", Name: "x", Entity: ent("h1", "app", "db"), Start: t0.Add(time.Minute), Summary: "x", JoinOnly: true}
	// The cache's db: the same workload as the join-only signal, but neither the api's group nor its workload.
	cache, _ := sig("deviation/cache-db", ent("h1", "", "db"), t0.Add(5*time.Minute), time.Hour)

	c := correlate.New(time.UTC)
	c.Update(detect.Result{Opened: []detect.Signal{api}}, t0)
	c.Update(detect.Result{Opened: []detect.Signal{ml}}, ml.Start)
	if j := c.Joins(); len(j) != 1 || j[0].Signal != ml.ID {
		t.Fatalf("joins %+v, want the join-only signal in the api's candidate, as evidence", j)
	}
	opened, _, _ := c.Update(detect.Result{Opened: []detect.Signal{cache}}, cache.Start)
	if len(opened) != 1 || opened[0].Primary().ID != cache.ID {
		t.Fatalf("opened %+v, want the cache's own candidate", opened)
	}
	if r := c.Refused(); len(r) != 1 || r[0].Signal != cache.ID || r[0].Through != ml.ID || r[0].Reason != correlate.RefusedJoinOnly {
		t.Errorf("refused %+v, want the link through the join-only signal", r)
	}

	// The join-only signal ends and comes back: it joins its own candidate through its earlier self.
	ended := ml
	ended.End = t0.Add(10 * time.Minute)
	c.Update(detect.Result{Closed: []detect.Signal{ended}}, ended.End)
	again := ml
	again.Start = t0.Add(15 * time.Minute)
	c.Update(detect.Result{Opened: []detect.Signal{again}}, again.Start)
	if j := c.Joins(); len(j) != 1 || j[0].Signal != ml.ID || !strings.Contains(j[0].Candidate, api.ID) {
		t.Errorf("joins %+v, want the join-only signal back in the api's candidate", j)
	}
}

// TestNoScopeDoesNotBridge: a signal without a scope, such as a trace service without a host, joins a candidate on a
// scope where its workload runs, but through it no other scope joins; it doesn't merge candidates on different
// scopes; and while a candidate has no scope, the first one joins through it.
func TestNoScopeDoesNotBridge(t *testing.T) {
	svc := inventory.Entity{Workload: inventory.Ref{Label: "service", Value: "nginx"}}
	nginx1, _ := sig("template/nginx1", ent("h1", "proxy", "nginx"), t0, time.Hour)
	nginx2, _ := sig("template/nginx2", ent("h2", "proxy", "nginx"), t0.Add(10*time.Minute), time.Hour)
	span, _ := sig("deviation/span_latency", svc, t0.Add(5*time.Minute), time.Hour)

	// Through the trace service, h2's nginx doesn't join h1's candidate.
	c := correlate.New(time.UTC)
	c.Update(detect.Result{Opened: []detect.Signal{nginx1}}, t0)
	c.Update(detect.Result{Opened: []detect.Signal{span}}, span.Start)
	if j := c.Joins(); len(j) != 1 || j[0].Signal != span.ID || j[0].Reason != correlate.LinkSameWorkload {
		t.Fatalf("joins %+v, want the trace service in h1's nginx candidate", j)
	}
	opened, _, _ := c.Update(detect.Result{Opened: []detect.Signal{nginx2}}, nginx2.Start)
	if len(opened) != 1 || opened[0].Primary().ID != nginx2.ID {
		t.Fatalf("opened %+v, want h2's nginx in a candidate of its own", opened)
	}
	if r := c.Refused(); len(r) != 1 || r[0].Through != span.ID || r[0].Reason != correlate.RefusedNoScope {
		t.Errorf("refused %+v, want the link through the trace service", r)
	}

	// With both hosts' candidates open, the trace service joins the older and merges nothing.
	c = correlate.New(time.UTC)
	c.Update(detect.Result{Opened: []detect.Signal{nginx1}}, t0)
	c.Update(detect.Result{Opened: []detect.Signal{nginx2}}, nginx2.Start)
	late := span
	late.Start = nginx2.Start.Add(time.Minute)
	_, _, merged := c.Update(detect.Result{Opened: []detect.Signal{late}}, late.Start)
	if open := c.Open(); len(merged) != 0 || len(open) != 2 || len(open[0].Signals) != 2 || len(open[1].Signals) != 1 {
		t.Errorf("merged %+v, open %+v: want h1's candidate with the trace service, h2's alone", merged, open)
	}
	if r := c.Refused(); len(r) != 1 || !strings.Contains(r[0].Candidate, nginx2.ID) || r[0].Reason != correlate.RefusedNoScope {
		t.Errorf("refused %+v, want the merge of h2's candidate", r)
	}

	// A candidate the trace service opened takes the first host through it, and only that one.
	c = correlate.New(time.UTC)
	first := span
	first.Start = t0
	c.Update(detect.Result{Opened: []detect.Signal{first}}, t0)
	c.Update(detect.Result{Opened: []detect.Signal{nginx1}}, t0.Add(time.Minute))
	opened, _, _ = c.Update(detect.Result{Opened: []detect.Signal{nginx2}}, nginx2.Start)
	if open := c.Open(); len(opened) != 1 || len(open) != 2 || len(open[0].Signals) != 2 {
		t.Errorf("opened %+v, open %+v: want the trace service's candidate with h1's nginx, and h2's on its own", opened, open)
	}
}

// TestResumeMergesNothing: after a crash, a host-level signal comes back with a start of its own, as the learned
// models' do, within the host window of a container's problem that opened on its host since the restart. It returns
// to its earlier self's candidate and merges nothing: the container's problem stays a candidate of its own, judged on
// its own, rather than drawn into one that has been open for hours about something else.
func TestResumeMergesNothing(t *testing.T) {
	host := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "db1"}, Group: inventory.Ref{Label: "job", Value: "search"}}
	stopped := t0.Add(5 * time.Hour)
	index, _ := sig("index_reads", host, t0, 0)
	c := correlate.New(time.UTC)
	c.Resume([]correlate.Candidate{{ID: "index", Fingerprint: "index", Start: t0, LastActive: t0, Signals: []detect.Signal{index}}}, stopped, nil)
	media, mediaEnds := sig("media_errors", ent("db1", "shop", "media"), stopped.Add(time.Minute), 30*time.Minute)
	again, againEnds := sig("index_reads", host, stopped.Add(3*time.Minute), 40*time.Minute)
	got := feed(c, stopped.Add(time.Minute), stopped.Add(2*time.Hour), []detect.Signal{media, again}, []detect.Signal{mediaEnds, againEnds}, nil)
	byID := map[string]correlate.Candidate{}
	for _, cand := range got {
		byID[cand.ID] = cand
	}
	if len(got) != 2 || len(byID["index"].Signals) != 2 || byID["index"].Signals[1].Start != again.Start {
		t.Fatalf("closed %+v: want the index candidate with its signal again, and the media errors apart", got)
	}
	for id, cand := range byID {
		if id != "index" && (len(cand.Signals) != 1 || cand.Signals[0].ID != "media_errors") {
			t.Errorf("%s: %+v, want the media errors alone", id, cand.Signals)
		}
	}
}

// TestNotifiedSurvivesMerge: a signal links an older candidate with a newer one whose finding notified. The older is
// folded into the notified one, not the other way, so the alert carries on rather than resolving while the older,
// judged again, notifies the same problem afresh. When both notified, they stay apart, each with its alert, and the
// link that would have folded them is refused.
func TestNotifiedSurvivesMerge(t *testing.T) {
	api, _ := sig("api_errors", ent("web1", "shop", "api"), t0, 0)
	worker, _ := sig("worker_errors", ent("web1", "shop", "worker"), t0.Add(40*time.Minute), 0)
	// The worker's queue, read with a lag, starts within the join window of the api's errors, and is the worker's own.
	queue, _ := sig("worker_queue", ent("web1", "shop", "worker"), t0.Add(20*time.Minute), 0)

	setup := func(notified ...string) (*correlate.Correlator, map[string]string) {
		c := correlate.New(time.UTC)
		c.Update(detect.Result{Opened: []detect.Signal{api}}, t0)
		c.Update(detect.Result{Opened: []detect.Signal{worker}}, worker.Start)
		ids := map[string]string{}
		for _, cand := range c.Open() {
			ids[cand.Signals[0].ID] = cand.ID
		}
		if len(ids) != 2 {
			t.Fatalf("open %+v: want the api's and the worker's errors apart", c.Open())
		}
		for _, n := range notified {
			if !c.MarkNotified(ids[n]) || c.MarkNotified(ids[n]) {
				t.Fatalf("MarkNotified %s: want true once, then false", n)
			}
		}
		return c, ids
	}

	c, ids := setup("worker_errors")
	_, _, merged := c.Update(detect.Result{Opened: []detect.Signal{queue}}, t0.Add(45*time.Minute))
	open := c.Open()
	if len(merged) != 1 || merged[0].ID != ids["api_errors"] || merged[0].Into != ids["worker_errors"] ||
		len(open) != 1 || open[0].ID != ids["worker_errors"] || len(open[0].Signals) != 3 || !open[0].Notified {
		t.Errorf("merged %+v, open %+v: want the api's candidate folded into the notified worker's", merged, open)
	}

	c, ids = setup("worker_errors", "api_errors")
	_, _, merged = c.Update(detect.Result{Opened: []detect.Signal{queue}}, t0.Add(45*time.Minute))
	refused := c.Refused()
	if len(merged) != 0 || len(c.Open()) != 2 || len(refused) != 1 || refused[0].Reason != correlate.RefusedNotified ||
		refused[0].Candidate != ids["worker_errors"] {
		t.Errorf("merged %+v, open %d, refused %+v: want both kept, the link to the worker's refused as notified", merged, len(c.Open()), refused)
	}
}

// TestSealed: a sealed candidate takes no new signals: one that links to it opens a candidate of its own, and the
// refusal is reported, while a later occurrence of one of its own signals still joins it, merging nothing else it
// links to. The seal shows in its snapshots, so it's saved, and comes back with Resume.
func TestSealed(t *testing.T) {
	api, _ := sig("deviation/api", ent("h1", "app", "api"), t0, time.Hour)
	db, _ := sig("deviation/db", ent("h1", "app", "db"), t0.Add(5*time.Minute), time.Hour)
	c := correlate.New(time.UTC)
	opened, _, _ := c.Update(detect.Result{Opened: []detect.Signal{api}}, t0)
	id := opened[0].ID
	if !c.Seal(id) || c.Seal(id) || c.Seal("no such candidate") {
		t.Fatal("Seal: want true once for the open candidate, then false")
	}
	if open := c.Open(); len(open) != 1 || !open[0].Sealed {
		t.Fatalf("open %+v, want the candidate sealed", open)
	}
	opened, _, _ = c.Update(detect.Result{Opened: []detect.Signal{db}}, db.Start)
	if len(opened) != 1 || opened[0].Primary().ID != db.ID {
		t.Fatalf("opened %+v, want the db in a candidate of its own", opened)
	}
	if r := c.Refused(); len(r) != 1 || r[0].Candidate != id || r[0].Reason != correlate.RefusedSealed {
		t.Errorf("refused %+v, want the link to the sealed candidate", r)
	}

	// The api's signal ends and comes back: it joins its sealed candidate, and the db's, which it also links to,
	// stays apart.
	ended := api
	ended.End = t0.Add(10 * time.Minute)
	c.Update(detect.Result{Closed: []detect.Signal{ended}}, ended.End)
	again := api
	again.Start = t0.Add(15 * time.Minute)
	_, _, merged := c.Update(detect.Result{Opened: []detect.Signal{again}}, again.Start)
	if j := c.Joins(); len(merged) != 0 || len(j) != 1 || j[0].Candidate != id {
		t.Fatalf("joins %+v, merged %+v: want the api back in its sealed candidate, merging nothing", j, merged)
	}
	open := c.Open()
	if len(open) != 2 || len(open[0].Signals) != 2 || len(open[1].Signals) != 1 {
		t.Fatalf("open %+v, want the sealed candidate with the api twice, and the db's alone", open)
	}

	r := correlate.New(time.UTC)
	r.Resume(open, again.Start, nil)
	if got := r.Open(); !got[0].Sealed || got[1].Sealed {
		t.Errorf("resumed %+v, want the seal kept", got)
	}
}

// TestNoScopeStartsTogether: a signal without a scope, such as a trace service without a host, names its workload on
// every scope, so it links to the same workload on a scope only when they start together, not for as long as that
// one's candidate is open; the same workload on one scope, or without one on both, links all along.
func TestNoScopeStartsTogether(t *testing.T) {
	svc := inventory.Entity{Workload: inventory.Ref{Label: "service", Value: "nginx"}}
	nginx, _ := sig("template/nginx", ent("h1", "proxy", "nginx"), t0, 3*time.Hour)
	late, _ := sig("deviation/span_latency", svc, t0.Add(2*time.Hour), time.Hour)
	c := correlate.New(time.UTC)
	c.Update(detect.Result{Opened: []detect.Signal{nginx}}, t0)
	opened, _, _ := c.Update(detect.Result{Opened: []detect.Signal{late}}, late.Start)
	if len(opened) != 1 || opened[0].Primary().ID != late.ID || len(c.Joins()) != 0 {
		t.Fatalf("opened %+v, joins %+v: want the trace service's own candidate, two hours after h1's nginx", opened, c.Joins())
	}

	// On the same scope, the same workload joins hours later; apart from the trace service's start, it merges nothing.
	again, _ := sig("deviation/nginx_cpu", ent("h1", "proxy", "nginx"), t0.Add(165*time.Minute), time.Hour)
	c.Update(detect.Result{Opened: []detect.Signal{again}}, again.Start)
	if j := c.Joins(); len(j) != 1 || j[0].Signal != again.ID || j[0].Reason != correlate.LinkSameWorkload || !strings.Contains(j[0].Candidate, nginx.ID) {
		t.Errorf("joins %+v, want h1's nginx CPU in its nginx candidate, the same workload", j)
	}
	// Without a scope on both, too.
	more, _ := sig("deviation/span_errors", svc, t0.Add(4*time.Hour), time.Hour)
	c.Update(detect.Result{Opened: []detect.Signal{more}}, more.Start)
	if j := c.Joins(); len(j) != 1 || j[0].Signal != more.ID || !strings.Contains(j[0].Candidate, late.ID) {
		t.Errorf("joins %+v, want the trace service's errors in its latency candidate", j)
	}
}

// TestChangeOn: a change explains a learned model's signal when it's on the same workload or group, or on the host
// itself, and timed within the window; not a change elsewhere on the host, on another host, or without an entity.
func TestChangeOn(t *testing.T) {
	api := ent("web1", "shop", "api")
	at := func(e inventory.Entity, m time.Duration) detect.Change {
		return detect.Change{At: t0.Add(m * time.Minute), Kind: detect.ChangeRestart, Name: "start", Entity: e}
	}
	host := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "web1"}}
	for _, tc := range []struct {
		name string
		ch   detect.Change
		want bool
	}{
		{"its own restart", at(api, 0), true},
		{"its group's", at(ent("web1", "shop", ""), 0), true},
		{"the same workload with no host", at(ent("", "", "api"), 0), true},
		{"its host's reboot", at(host, 0), true},
		{"another container on its host", at(ent("web1", "blog", "wordpress"), 0), false},
		{"another job on its host", at(inventory.Entity{Scope: host.Scope, Group: inventory.Ref{Label: "job", Value: "prometheus"}}, 0), false},
		{"the same workload on another host", at(ent("web2", "shop", "api"), 0), false},
		{"without an entity", at(inventory.Entity{}, 0), false},
		{"too early", at(api, -20), false},
		{"too late", at(api, 10), false},
	} {
		_, got := correlate.ChangeOn([]detect.Change{tc.ch}, api, t0.Add(-15*time.Minute), t0.Add(5*time.Minute))
		if got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
	// A host-level signal, such as a node exporter's, is explained by the host's own change, not a container's.
	node := inventory.Entity{Scope: inventory.Ref{Label: "host", Value: "web1"}, Group: inventory.Ref{Label: "job", Value: "node"}}
	if _, ok := correlate.ChangeOn([]detect.Change{at(api, 0)}, node, t0.Add(-time.Hour), t0); ok {
		t.Error("a container's restart explains its host's node exporter")
	}
	if _, ok := correlate.ChangeOn([]detect.Change{at(host, 0)}, node, t0.Add(-time.Hour), t0); !ok {
		t.Error("the host's reboot doesn't explain its node exporter")
	}
	if _, ok := correlate.ChangeOn([]detect.Change{at(node, 0)}, node, t0.Add(-time.Hour), t0); !ok {
		t.Error("the node exporter's own restart doesn't explain its signal")
	}

	// The correlator keeps the changes of the last two hours for it.
	c := correlate.New(time.UTC)
	c.Update(detect.Result{Changes: []detect.Change{at(api, 0)}}, t0)
	if got := c.Changes(); len(got) != 1 {
		t.Errorf("changes kept: %+v", got)
	}
	c.Update(detect.Result{}, t0.Add(correlate.ChangeWindow+time.Minute))
	if got := c.Changes(); len(got) != 0 {
		t.Errorf("changes kept past the window: %+v", got)
	}
}

// TestKeepChanges: with changes kept for longer, a signal that opens its candidate hours after it began still finds
// the restart it followed, and its candidate carries it; one older than ChangeWindow when the signal began isn't
// attached. Changes are never kept for less than ChangeWindow.
func TestKeepChanges(t *testing.T) {
	api := ent("web1", "shop", "api")
	restart := func(at time.Time) detect.Change {
		return detect.Change{At: at, Kind: detect.ChangeRestart, Name: "start", Entity: api}
	}
	late := func(keep time.Duration) []detect.Change {
		c := correlate.New(time.UTC)
		c.KeepChanges(keep)
		c.Update(detect.Result{Changes: []detect.Change{restart(t0.Add(-correlate.ChangeWindow - time.Minute)), restart(t0)}}, t0.Add(time.Minute))
		c.Update(detect.Result{}, t0.Add(149*time.Minute)) // old changes go at each update's end
		s, _ := sig("cpu", api, t0.Add(time.Minute), 0)
		opened, _, _ := c.Update(detect.Result{Opened: []detect.Signal{s}}, t0.Add(150*time.Minute))
		if len(opened) != 1 {
			t.Fatalf("opened %+v: want one candidate", opened)
		}
		return opened[0].Changes
	}
	if got := late(0); len(got) != 0 {
		t.Errorf("changes kept for ChangeWindow, attached 2.5 hours on: %+v", got)
	}
	if got := late(6 * time.Hour); len(got) != 1 || !got[0].At.Equal(t0) {
		t.Errorf("changes kept for 6 hours, attached 2.5 hours on: %+v, want the restart just before the signal", got)
	}
}
