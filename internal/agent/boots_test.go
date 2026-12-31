package agent_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/query"
	"github.com/Scrin/detective/internal/redact"
)

// bootTimes answers with each host's boot time while the host reports: hosts maps a host's labels to the times it
// booted, in order, and silent to when it stopped reporting before its last boot.
type bootTimes struct {
	hosts []bootedHost
	reads int
	err   error
}

type bootedHost struct {
	labels map[string]string
	// boots are when it booted, and down how long before the last of them it stopped reporting. A host that's off
	// hasn't come back from its last.
	boots []time.Time
	down  time.Duration
	off   bool
}

func (s *bootTimes) Range(_ context.Context, _ string, _, t time.Time, _ time.Duration) ([]query.Series, error) {
	s.reads++
	if s.err != nil {
		return nil, s.err
	}
	var out []query.Series
	for _, h := range s.hosts {
		boot := h.boots[0]
		if n := len(h.boots); n > 1 && !t.Before(h.boots[n-1].Add(-h.down)) {
			if boot = h.boots[n-1]; h.off || t.Before(boot) {
				continue // down
			}
		}
		out = append(out, query.Series{Labels: h.labels, Points: []query.Point{{T: t, V: float64(boot.UnixMilli()) / 1000}}})
	}
	return out, nil
}

var bootsAt = time.Date(2026, 11, 10, 2, 0, 0, 0, time.UTC)

// onHost is a host in zone that has been up for a month and, with minutes given, booted that many after bootsAt,
// having been down for five.
func onHost(name, zone string, minutes ...int) bootedHost {
	h := bootedHost{labels: map[string]string{"host": name, "job": "node", "region": "eu"}, boots: []time.Time{bootsAt.AddDate(0, -1, 0)}, down: 5 * time.Minute}
	if zone != "" {
		h.labels["zone"] = zone
	}
	for _, m := range minutes {
		h.boots = append(h.boots, bootsAt.Add(time.Duration(m)*time.Minute))
	}
	return h
}

func off(h bootedHost) bootedHost {
	h.off = true
	return h
}

func bootsItem(t *testing.T, src *bootTimes, q detect.Boots, start, now time.Time, masked ...string) (agent.Evidence, bool) {
	t.Helper()
	red, err := redact.New(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	jobs := map[string][]string{}
	for _, l := range masked {
		jobs[l] = nil
	}
	red.MaskLabels(jobs)
	b := &agent.Builder{Sources: detect.Sources{Metrics: src}, Redact: red, Location: time.UTC, Boots: func() []detect.Boots { return []detect.Boots{q} }}
	c := correlate.Candidate{ID: "c", Start: start, Signals: []detect.Signal{{ID: "s", Start: start, Summary: "errors rose"}}}
	items := b.Build(t.Context(), c, nil, now).Items
	i := slices.IndexFunc(items, func(e agent.Evidence) bool { return e.Kind == "restarts" })
	if i < 0 {
		return agent.Evidence{}, false
	}
	return items[i], true
}

func TestBoots(t *testing.T) {
	byHost := detect.Boots{Query: "boots", Hosts: []string{"host", "node", "instance"}, Shared: []string{"region", "zone", "host"}}
	inCluster := func(cluster, instance string, minutes ...int) bootedHost {
		h := onHost("", "", minutes...)
		h.labels = map[string]string{"cluster": cluster, "instance": instance}
		return h
	}
	for _, tc := range []struct {
		name  string
		hosts []bootedHost
		q     detect.Boots
		after time.Duration // when it's judged, after bootsAt; 20 minutes unless set
		want  string        // empty: no item
	}{
		{
			name:  "a whole site",
			hosts: []bootedHost{onHost("web1", "north", 1), onHost("db1", "north", 4), onHost("web2", "south"), onHost("db2", "south"), onHost("vm1", "north", 5)},
			want: "3 hosts booted between 02:01 and 02:05: every host with zone=north (db1, vm1, web1).\n" +
				"The other 2 hosts didn't boot then: db2, web2.",
		},
		{
			name:  "some still down",
			hosts: []bootedHost{onHost("web1", "north", 1), onHost("db1", "north", 1), off(onHost("vm1", "north", 1)), onHost("web2", "south")},
			want: "2 hosts booted at 02:01: 2 of the 3 hosts with zone=north (db1, web1).\n" +
				"1 host reported at 01:00 and doesn't now, so may still be down: vm1.\n" +
				"The other host didn't boot then: web2.",
		},
		{
			name:  "nothing in common",
			hosts: []bootedHost{onHost("web1", "north", 1), onHost("web2", "south", 2), onHost("db1", "north"), onHost("db2", "south")},
			want:  "2 hosts booted between 02:01 and 02:02: web1, web2.\nThe other 2 hosts didn't boot then: db1, db2.",
		},
		{
			name:  "every host",
			hosts: []bootedHost{onHost("web1", "north", 1), onHost("web2", "south", 2)},
			want:  "2 hosts booted between 02:01 and 02:02: all the hosts there are (web1, web2).",
		},
		{
			name:  "one apart from the rest",
			hosts: []bootedHost{onHost("web1", "", 1), onHost("web2", "", 2), onHost("db1", "", 15), onHost("db2", "")},
			want: "2 hosts booted between 02:01 and 02:02: web1, web2.\n1 host booted on its own, at 02:15: db1.\n" +
				"The other host didn't boot then: db2.",
		},
		{
			name:  "the scope is a cluster",
			hosts: []bootedHost{inCluster("a", "10.0.0.1", 1), inCluster("a", "10.0.0.2", 2), inCluster("b", "10.0.0.3"), inCluster("b", "10.0.0.4")},
			q:     detect.Boots{Query: "boots", Hosts: []string{"cluster", "node", "instance"}, Shared: []string{"cluster"}},
			want: "2 hosts booted between 02:01 and 02:02: every host with cluster=a (10.0.0.1, 10.0.0.2).\n" +
				"The other 2 hosts didn't boot then: 10.0.0.3, 10.0.0.4.",
		},
		{
			name:  "judged days later",
			hosts: []bootedHost{onHost("web1", "", 1), onHost("web2", "", 2), onHost("db1", "")},
			after: 50 * time.Hour,
			want:  "2 hosts booted between 2026-11-10 02:01 and 2026-11-10 02:02: web1, web2.\nThe other host didn't boot then: db1.",
		},
		{name: "one host", hosts: []bootedHost{onHost("web1", "north", 1), onHost("web2", "north")}},
		{name: "one at a time", hosts: []bootedHost{onHost("web1", "north", 1), onHost("web2", "north", 12), onHost("db1", "north")}},
		{name: "long before the problem", hosts: []bootedHost{onHost("web1", "north", -62), onHost("web2", "north", -61)}},
		{name: "no name", hosts: []bootedHost{{labels: map[string]string{}, boots: []time.Time{bootsAt}}, {labels: map[string]string{}, boots: []time.Time{bootsAt}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, after := byHost, 20*time.Minute
			if tc.q.Query != "" {
				q = tc.q
			}
			if tc.after != 0 {
				after = tc.after
			}
			it, ok := bootsItem(t, &bootTimes{hosts: tc.hosts}, q, bootsAt, bootsAt.Add(after))
			if it.Text != tc.want || ok != (tc.want != "") {
				t.Errorf("got\n%s\nwant\n%s", it.Text, tc.want)
			}
		})
	}
}

// TestBootsReads checks that a judgement when nothing booted costs one query, and that names a config masks stay out.
func TestBootsReads(t *testing.T) {
	q := detect.Boots{Query: "boots", Hosts: []string{"host"}, Shared: []string{"zone"}}
	quiet := &bootTimes{hosts: []bootedHost{onHost("web1", "north"), onHost("web2", "north")}}
	if _, ok := bootsItem(t, quiet, q, bootsAt, bootsAt.Add(time.Minute)); ok || quiet.reads != 1 {
		t.Errorf("with no boots: item %v after %d queries, want none after 1", ok, quiet.reads)
	}
	it, _ := bootsItem(t, &bootTimes{hosts: []bootedHost{onHost("web1", "north", 1), onHost("web2", "north", 1), onHost("db1", "south")}}, q, bootsAt, bootsAt.Add(5*time.Minute), "host", "zone")
	for _, name := range []string{"web1", "web2", "db1", "north"} {
		if it.Text == "" || strings.Contains(it.Text, name) {
			t.Errorf("%s isn't masked:\n%s", name, it.Text)
		}
	}
	many := &bootTimes{}
	for i := range 25 {
		many.hosts = append(many.hosts, onHost(fmt.Sprintf("web%02d", i), "", 1))
	}
	if it, _ := bootsItem(t, many, q, bootsAt, bootsAt.Add(5*time.Minute)); !strings.Contains(it.Text, "web19") || strings.Contains(it.Text, "web20") {
		t.Errorf("25 hosts, want 20 named:\n%s", it.Text)
	}
}

// freshTimes can be asked for values no older than a lookback, as the metrics store can.
type freshTimes struct {
	bootTimes
	lookback time.Duration
}

func (s *freshTimes) RangeLookback(ctx context.Context, q string, start, end time.Time, step, lookback time.Duration) ([]query.Series, error) {
	s.lookback = lookback
	return s.Range(ctx, q, start, end, step)
}

// TestBootsFresh checks that a host that went silent minutes ago isn't taken for one that's up, as the store repeats
// a series' last sample for five minutes.
func TestBootsFresh(t *testing.T) {
	red, _ := redact.New(nil, nil)
	src := &freshTimes{}
	b := &agent.Builder{Sources: detect.Sources{Metrics: src}, Redact: red, Location: time.UTC, Boots: func() []detect.Boots { return []detect.Boots{{Query: "boots", Hosts: []string{"host"}}} }}
	b.Build(t.Context(), correlate.Candidate{ID: "c", Start: bootsAt, Signals: []detect.Signal{{ID: "s", Start: bootsAt}}}, nil, bootsAt)
	if src.lookback <= 0 || src.lookback >= 5*time.Minute {
		t.Errorf("read with a lookback of %s, want one under the store's 5m", src.lookback)
	}
}

// TestBootsMissing checks that boot times that can't be read are counted, and leave the item out.
func TestBootsMissing(t *testing.T) {
	red, _ := redact.New(nil, nil)
	var missing []string
	b := &agent.Builder{
		Sources: detect.Sources{Metrics: &bootTimes{err: errors.New("down")}}, Redact: red, Location: time.UTC,
		Boots:   func() []detect.Boots { return []detect.Boots{{Query: "boots", Hosts: []string{"host"}}} },
		Missing: func(item string) { missing = append(missing, item) },
	}
	c := correlate.Candidate{ID: "c", Start: bootsAt, Signals: []detect.Signal{{ID: "s", Start: bootsAt, Summary: "errors rose"}}}
	p := b.Build(t.Context(), c, nil, bootsAt.Add(5*time.Minute))
	if !slices.Contains(missing, "restarts") || slices.ContainsFunc(p.Items, func(e agent.Evidence) bool { return e.Kind == "restarts" }) {
		t.Errorf("missing %v, items %v; want restarts missing", missing, p.Items)
	}
}
