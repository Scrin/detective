package agent

import (
	"fmt"
	"maps"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/query"
)

// SelfLoad is Detective's record of its own requests to its backends.
type SelfLoad interface {
	View(from, to time.Time) query.LoadView
}

// SelfSpan is how much of Detective's own load the self item looks at, up to the triage: enough to know its usual
// load.
const SelfSpan = 48 * time.Hour

// The self item's window and thresholds.
const (
	// selfBefore is how long before a candidate started Detective's own load is shown, and selfStartNear how long
	// before it a start of Detective's counts as near.
	selfBefore    = 30 * time.Minute
	selfStartNear = time.Hour
	// selfUsual is how much of Detective's steady load, outside its start and the window, makes its usual rate known.
	selfUsual = 30 * time.Minute
	// A minute is a burst when it has selfBurstFactor times the usual requests and selfBurstMin more.
	selfBurstFactor = 3
	selfBurstMin    = 30
	selfRows        = 24
)

// addSelf adds what Detective itself sent to its backends around the candidate, when that was out of the ordinary:
// Detective started near it, or sent far more than usual in a minute of it. A start reads days of history at once,
// which shows as load on the backends Detective reads. Ordinary load gets no item: replayed triages read one that said
// so as a reason to blame Detective all the same.
func (b *Builder) addSelf(p *Pack, c correlate.Candidate, now time.Time) {
	if b.Self == nil {
		return
	}
	from := c.Start.Add(-selfBefore).Truncate(time.Minute)
	all := b.Self.View(now.Add(-SelfSpan), now)
	if all.Started.IsZero() {
		return
	}
	backends := map[string]bool{}
	for _, m := range all.Minutes {
		for k := range m.Backends {
			backends[k] = true
		}
	}
	names := slices.Sorted(maps.Keys(backends))
	if len(names) == 0 {
		return
	}
	// A minute is the start's when it began before Detective was ready.
	starting := func(t time.Time) bool {
		return !t.Before(all.Started.Truncate(time.Minute)) && (all.Ready.IsZero() || t.Before(all.Ready))
	}
	usual, known := usualLoad(all, names, from, now, starting)
	startNear := !all.Started.Before(c.Start.Add(-selfStartNear)) && !all.Started.After(now)
	var bursts []string
	if known {
		for _, m := range all.Minutes {
			if m.At.Before(from) || starting(m.At) {
				continue // a start is told of whole, below
			}
			var busy []string
			for _, n := range names {
				if r := m.Backends[n].Requests; float64(r) >= max(selfBurstFactor*usual[n], usual[n]+selfBurstMin) {
					busy = append(busy, fmt.Sprintf("%d to %s", r, n))
				}
			}
			if len(busy) > 0 {
				bursts = append(bursts, fmt.Sprintf("%s %s", m.At.In(b.Location).Format("15:04"), strings.Join(busy, " and ")))
			}
		}
	}
	if !startNear && len(bursts) == 0 {
		return
	}

	var t strings.Builder
	t.WriteString("Detective, the system making this triage, sends these requests itself. They can only explain load on the backends below and on the hosts that serve them.\n")
	t.WriteString(b.describe(names))
	if startNear {
		fmt.Fprintf(&t, "Detective started at %s", all.Started.In(b.Location).Format("15:04"))
		if all.Ready.IsZero() {
			t.WriteString(" and is still reading the days of history it starts with")
		} else {
			fmt.Fprintf(&t, " and read the days of history it starts with until %s", all.Ready.In(b.Location).Format("15:04"))
		}
		t.WriteString(". It answers scrapes and health checks within seconds of starting, so its start doesn't explain its own scrape target being down.\n")
		var tally []string
		for _, n := range names {
			var sum query.Tally
			for _, m := range all.Minutes {
				if starting(m.At) {
					sum.Requests += m.Backends[n].Requests
					sum.Lines += m.Backends[n].Lines
				}
			}
			s := fmt.Sprintf("%d requests to %s", sum.Requests, n)
			if sum.Lines > 0 {
				s += fmt.Sprintf(" reading %d log lines", sum.Lines)
			}
			tally = append(tally, s)
		}
		fmt.Fprintf(&t, "while starting: %s\n", strings.Join(tally, ", "))
	}
	if known {
		fmt.Fprintf(&t, "usually about %s\n", perMinute(usual, names))
	} else {
		t.WriteString("usually: not known yet, Detective hasn't run long enough since it started\n")
	}
	if len(bursts) > 0 {
		if len(bursts) > 10 {
			bursts = append(bursts[:10], fmt.Sprintf("and %d more", len(bursts)-10))
		}
		fmt.Fprintf(&t, "minutes with far more requests than usual: %s\n", strings.Join(bursts, "; "))
	}
	t.WriteString(selfTable(all, names, from, now, c.Start, starting, b.Location))
	p.Add(b.Redact, "self", "Detective's own requests to its backends", t.String(), false)
}

// SelfBackends names each backend the self item counts requests to, by the host Detective reaches it at, such as
// "the metrics store at metrics.example.com", for Builder.SelfBackends.
func SelfBackends(cfg *config.Config) map[string]string {
	out := map[string]string{}
	for name, s := range map[string]*config.Source{query.BackendPrometheus: cfg.Sources.Prometheus, query.BackendLoki: cfg.Sources.Loki} {
		what := map[string]string{query.BackendPrometheus: "the metrics store", query.BackendLoki: "Loki"}[name]
		switch {
		case s == nil:
			continue
		case s.ViaGrafana() && cfg.Sources.Grafana != nil:
			out[name] = what + " through Grafana at " + host(cfg.Sources.Grafana.URL)
		default:
			out[name] = what + " at " + host(s.URL)
		}
	}
	return out
}

// host is a URL's host, or the URL when it has none.
func host(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return u.Host
	}
	return raw
}

// describe says what each backend is, a line each, such as "prometheus is the metrics store at metrics.example.com".
func (b *Builder) describe(names []string) string {
	var s strings.Builder
	for _, n := range names {
		desc := n
		if d := b.SelfBackends[n]; d != "" {
			desc = d
		}
		fmt.Fprintf(&s, "%s is %s\n", n, desc)
	}
	return s.String()
}

// perMinute says requests a minute to each backend: "4 requests a minute to loki and 30 to prometheus".
func perMinute(usual map[string]float64, names []string) string {
	parts := make([]string, 0, len(names))
	for i, n := range names {
		if i == 0 {
			parts = append(parts, fmt.Sprintf("%s requests a minute to %s", number(usual[n]), n))
		} else {
			parts = append(parts, fmt.Sprintf("%s to %s", number(usual[n]), n))
		}
	}
	return strings.Join(parts, " and ")
}

// usualLoad is the median of Detective's requests a minute to each backend, outside its start and from `from`
// on, and whether there's enough of it to tell.
func usualLoad(v query.LoadView, names []string, from, now time.Time, starting func(time.Time) bool) (map[string]float64, bool) {
	byMinute := map[int64]query.Minute{}
	for _, m := range v.Minutes {
		byMinute[m.At.Unix()/60] = m
	}
	first := v.Started.Truncate(time.Minute)
	if v.Since.After(first) {
		first = v.Since
	}
	counts := map[string][]float64{}
	steady := 0
	for t := first; t.Before(now.Truncate(time.Minute)); t = t.Add(time.Minute) {
		if starting(t) || !t.Before(from) {
			continue
		}
		steady++
		m := byMinute[t.Unix()/60]
		for _, n := range names {
			counts[n] = append(counts[n], float64(m.Backends[n].Requests))
		}
	}
	if time.Duration(steady)*time.Minute < selfUsual {
		return nil, false
	}
	usual := map[string]float64{}
	for _, n := range names {
		xs := counts[n]
		sort.Float64s(xs)
		usual[n] = xs[len(xs)/2]
	}
	return usual, true
}

// selfTable shows Detective's requests to each backend from `from`, or its start, to now, a row per few minutes,
// marking its start and the candidate's.
func selfTable(v query.LoadView, names []string, from, now, start time.Time, starting func(time.Time) bool, loc *time.Location) string {
	if from.Before(v.Started) {
		from = v.Started
	}
	step := max(5*time.Minute, (now.Sub(from) / selfRows).Truncate(time.Minute))
	from = from.Truncate(step)
	var b strings.Builder
	cols := make([]string, 0, len(names)+1)
	for _, n := range names {
		cols = append(cols, "requests to "+n)
	}
	lines := false
	for _, m := range v.Minutes {
		for _, t := range m.Backends {
			lines = lines || t.Lines > 0
		}
	}
	if lines {
		cols = append(cols, "log lines read")
	}
	fmt.Fprintf(&b, "every %s: %s\n", step, strings.Join(cols, ", "))
	for row := from; row.Before(now); row = row.Add(step) {
		end := row.Add(step)
		sums := make([]int, len(names))
		lineSum := 0
		busy := false
		for _, m := range v.Minutes {
			if m.At.Before(row) || !m.At.Before(end) {
				continue
			}
			for i, n := range names {
				sums[i] += m.Backends[n].Requests
				lineSum += m.Backends[n].Lines
			}
			busy = busy || starting(m.At)
		}
		cells := make([]string, 0, len(sums)+1)
		for _, s := range sums {
			cells = append(cells, fmt.Sprint(s))
		}
		if lines {
			cells = append(cells, fmt.Sprint(lineSum))
		}
		var marks []string
		if busy {
			marks = append(marks, "Detective starting")
		}
		if !start.Before(row) && start.Before(end) {
			marks = append(marks, "the candidate started")
		}
		mark := ""
		if len(marks) > 0 {
			mark = "  <- " + strings.Join(marks, ", ")
		}
		fmt.Fprintf(&b, "%s  %s%s\n", row.In(loc).Format("15:04"), strings.Join(cells, "  "), mark)
	}
	return b.String()
}
