package agent

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/query"
)

// Several hosts that boot at about the same time are one event, such as a power cut or a hypervisor's restart. A
// candidate's changes name the boots of its own hosts only, so what's left behind by that event looks caused by the
// one host's restart. This item says which hosts booted together, out of all whose boot time is known, and what
// they have in common.

const (
	// bootsBefore is how long before the candidate a boot may be. Which hosts there were is read there too, for those
	// that haven't come back.
	bootsBefore = time.Hour
	// bootsApart is the most time from one boot to the next among hosts that booted together.
	bootsApart = 10 * time.Minute
	// sameBoot is how far apart one host's boot time may read in two series of it.
	sameBoot = 5 * time.Second
	// maxBootHosts is the most hosts a list names.
	maxBootHosts = 20
)

// bootHost is a host whose boot time is known.
type bootHost struct {
	name   string
	labels map[string]string
	boot   time.Time
}

// addBoots lists the hosts that booted together from bootsBefore before the candidate on, when two or more did.
func (b *Builder) addBoots(ctx context.Context, p *Pack, c correlate.Candidate, now time.Time) {
	if b.Boots == nil || b.Sources.Metrics == nil {
		return
	}
	from, to := c.Start.Add(-bootsBefore), now
	if !c.End.IsZero() && c.End.Before(now) {
		to = c.End
	}
	var texts []string
	for _, q := range b.Boots() {
		text, err := b.bootsText(ctx, q, from, to, now)
		if err != nil {
			b.missed("restarts")
			logging.Or(b.Log).DebugContext(ctx, "evidence missing", "candidate", c.ID, "item", "restarts", "err", err)
			continue
		}
		if text != "" {
			texts = append(texts, text)
		}
	}
	if len(texts) > 0 {
		p.Add(b.Redact, "restarts", "hosts that booted at about the same time, among all the hosts whose boot time is known",
			strings.Join(texts, "\n"), false)
	}
}

// bootsText describes the hosts of q that booted together in [from, to], as known at now; empty when none did.
func (b *Builder) bootsText(ctx context.Context, q detect.Boots, from, to, now time.Time) (string, error) {
	up, err := b.valuesAt(ctx, q.Query, now)
	if err != nil {
		return "", err
	}
	label := hostLabel(q.Hosts, up)
	if label == "" {
		return "", nil
	}
	hosts := bootHosts(up, label)
	var groups [][]bootHost
	var others []bootHost
	for _, h := range hosts { // by boot time
		if h.boot.Before(from) || h.boot.After(to) {
			others = append(others, h)
			continue
		}
		if n := len(groups); n > 0 && h.boot.Sub(groups[n-1][len(groups[n-1])-1].boot) <= bootsApart {
			groups[n-1] = append(groups[n-1], h)
		} else {
			groups = append(groups, []bootHost{h})
		}
	}
	if !slices.ContainsFunc(groups, func(g []bootHost) bool { return len(g) > 1 }) {
		return "", nil
	}
	// Those that reported before and don't now may be down still, so they aren't among the ones that didn't boot.
	before, err := b.valuesAt(ctx, q.Query, from)
	if err != nil {
		return "", err
	}
	silent := slices.DeleteFunc(bootHosts(before, label), func(h bootHost) bool {
		return slices.ContainsFunc(hosts, func(o bootHost) bool { return o.name == h.name })
	})
	all := slices.Concat(hosts, silent)

	layout := "15:04"
	if to.Sub(from) > 23*time.Hour {
		layout = "2006-01-02 15:04"
	}
	clock := func(t time.Time) string { return t.In(b.Location).Format(layout) }
	var lines []string
	for _, g := range groups {
		first, last := clock(g[0].boot), clock(g[len(g)-1].boot)
		if len(g) == 1 {
			lines = append(lines, fmt.Sprintf("1 host booted on its own, at %s: %s.", first, b.hostNames(g, label)))
			continue
		}
		when := "at " + first
		if last != first {
			when = "between " + first + " and " + last
		}
		line := fmt.Sprintf("%d hosts booted %s: ", len(g), when)
		shared, total := inCommon(g, all, q.Shared, label)
		switch {
		case len(g) == len(all):
			line += "all the hosts there are (" + b.hostNames(g, label) + ")."
		case shared != "" && len(g) == total:
			line += "every host with " + shared + " (" + b.hostNames(g, label) + ")."
		case shared != "":
			line += fmt.Sprintf("%d of the %d hosts with %s (%s).", len(g), total, shared, b.hostNames(g, label))
		default:
			line += b.hostNames(g, label) + "."
		}
		lines = append(lines, line)
	}
	if len(silent) > 0 {
		who, dont := fmt.Sprintf("%d hosts", len(silent)), "don't"
		if len(silent) == 1 {
			who, dont = "1 host", "doesn't"
		}
		lines = append(lines, fmt.Sprintf("%s reported at %s and %s now, so may still be down: %s.", who, clock(from), dont, b.hostNames(silent, label)))
	}
	switch len(others) {
	case 0:
	case 1:
		lines = append(lines, "The other host didn't boot then: "+b.hostNames(others, label)+".")
	default:
		lines = append(lines, fmt.Sprintf("The other %d hosts didn't boot then: %s.", len(others), b.hostNames(others, label)))
	}
	return strings.Join(lines, "\n"), nil
}

// valuesAt reads each series' value at t, leaving out the ones that have ended where the store can tell.
func (b *Builder) valuesAt(ctx context.Context, q string, t time.Time) ([]query.Series, error) {
	if src, ok := b.Sources.Metrics.(lookbackSource); ok {
		return src.RangeLookback(ctx, q, t, t, time.Minute, toolLookback)
	}
	return b.Sources.Metrics.Range(ctx, q, t, t, time.Minute)
}

// hostLabel is the first of labels that names a host in every one of ss: a host has one boot time, while the hosts of
// a cluster have one each.
func hostLabel(labels []string, ss []query.Series) string {
	for _, l := range labels {
		boots, ok := map[string]float64{}, len(ss) > 0
		for _, s := range ss {
			v := s.Labels[l]
			if len(s.Points) == 0 {
				continue
			}
			at := s.Points[len(s.Points)-1].V
			if was, seen := boots[v]; v == "" || seen && max(was-at, at-was) > sameBoot.Seconds() {
				ok = false
				break
			}
			boots[v] = at
		}
		if ok {
			return l
		}
	}
	return ""
}

// bootHosts are the hosts of ss, as label names them, by when they booted.
func bootHosts(ss []query.Series, label string) []bootHost {
	var out []bootHost
	for _, s := range ss {
		name := s.Labels[label]
		if name == "" || len(s.Points) == 0 {
			continue
		}
		if !slices.ContainsFunc(out, func(h bootHost) bool { return h.name == name }) {
			sec := s.Points[len(s.Points)-1].V
			out = append(out, bootHost{name: name, labels: s.Labels, boot: time.UnixMilli(int64(sec * 1000))})
		}
	}
	slices.SortFunc(out, func(x, y bootHost) int {
		if d := x.boot.Compare(y.boot); d != 0 {
			return d
		}
		return strings.Compare(x.name, y.name)
	})
	return out
}

// inCommon is the label and value that hosts share and the fewest others of all have, as label=value, and how many of
// all have it; empty when they share none, or only one that all have.
func inCommon(hosts, all []bootHost, labels []string, host string) (shared string, total int) {
	for _, l := range labels {
		v := hosts[0].labels[l]
		if l == host || v == "" || slices.ContainsFunc(hosts, func(h bootHost) bool { return h.labels[l] != v }) {
			continue
		}
		n := 0
		for _, h := range all {
			if h.labels[l] == v {
				n++
			}
		}
		if n < len(all) && (shared == "" || n < total) {
			shared, total = l+"="+v, n
		}
	}
	return shared, total
}

// hostNames lists hosts by name, as the LLM may see them.
func (b *Builder) hostNames(hosts []bootHost, label string) string {
	names := make([]string, 0, len(hosts))
	for _, h := range hosts {
		names = append(names, b.Redact.Label(h.labels["job"], label, h.name))
	}
	slices.Sort(names)
	more := ""
	if n := len(names) - maxBootHosts; n > 0 {
		names, more = names[:maxBootHosts], fmt.Sprintf(" and %d more", n)
	}
	return strings.Join(names, ", ") + more
}
