package alerts

import (
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/alertmanager/pkg/labels"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/query"
)

// FiringQuery is the series of the alerts firing that Prometheus's and Mimir's rules write to the metrics store, the
// history a replay reads. Grafana's own alerts aren't in it.
const FiringQuery = `ALERTS{alertstate="firing"}`

// Episodes reads the firing alerts' episodes from series of FiringQuery over [from, to), sampled every step: each run
// of samples without a gap longer than two steps is one alert, from its first sample to a step after its last, or
// still firing when it runs to the end.
func Episodes(series []query.Series, to time.Time, step time.Duration) []Alert {
	var out []Alert
	for _, s := range series {
		ls := maps.Clone(s.Labels)
		delete(ls, "__name__")
		delete(ls, "alertstate")
		if ls["alertname"] == "" || len(s.Points) == 0 {
			continue
		}
		fp := Fingerprint(ls)
		points := slices.Clone(s.Points)
		slices.SortFunc(points, func(a, b query.Point) int { return a.T.Compare(b.T) })
		start, last := points[0].T, points[0].T
		flush := func() {
			a := Alert{Fingerprint: fp, Labels: maps.Clone(ls), Annotations: map[string]string{}, StartsAt: start, Received: start, LastSeen: last}
			if end := last.Add(step); end.Before(to) {
				a.EndsAt = end
			}
			out = append(out, a)
		}
		for _, p := range points[1:] {
			if p.T.Sub(last) > 2*step {
				flush()
				start = p.T
			}
			last = p.T
		}
		flush()
	}
	slices.SortFunc(out, func(a, b Alert) int {
		return cmpTime(a.StartsAt, b.StartsAt, strings.Compare(a.Fingerprint, b.Fingerprint))
	})
	return out
}

// Replay makes the signals of alerts over history, as the intake would have made them as they came: each episode's
// signal opens at its start and closes at its end, and beyond alerts.max_per_day in 24 hours, counted by start, they
// only join. Detective's own and those alerts.ignore matches are left out.
type Replay struct {
	mapping  inventory.Mapping
	episodes []Alert
}

// NewReplay returns a replay of episodes, sorted by start.
func NewReplay(cfg config.Alerts, mapping inventory.Mapping, episodes []Alert) *Replay {
	in := New(cfg, mapping, nil, nil, nil)
	var kept []Alert
	var taken []time.Time
	for _, a := range episodes {
		name := a.Name()
		if name == FindingAlertName || name == EnrichmentAlertName ||
			slices.ContainsFunc(in.ignore, func(ms labels.Matchers) bool { return matches(ms, a.Labels) }) {
			continue
		}
		taken = slices.DeleteFunc(taken, func(t time.Time) bool { return a.StartsAt.Sub(t) >= 24*time.Hour })
		a.JoinOnly = cfg.MaxPerDay > 0 && len(taken) >= cfg.MaxPerDay
		if !a.JoinOnly {
			taken = append(taken, a.StartsAt)
		}
		kept = append(kept, a)
	}
	return &Replay{mapping: mapping, episodes: kept}
}

// Evaluate returns the signals of an evaluation from from to to: those of the alerts that started in it, and those of
// the alerts that ended in it.
func (r *Replay) Evaluate(from, to time.Time) (opened, closed []detect.Signal) {
	for _, a := range r.episodes {
		if !a.StartsAt.Before(from) && a.StartsAt.Before(to) {
			opened = append(opened, Signal(r.mapping, Alert{Fingerprint: a.Fingerprint, Labels: a.Labels, Annotations: a.Annotations, StartsAt: a.StartsAt, JoinOnly: a.JoinOnly}))
		}
		if !a.EndsAt.IsZero() && !a.EndsAt.Before(from) && a.EndsAt.Before(to) {
			closed = append(closed, Signal(r.mapping, a))
		}
	}
	return opened, closed
}

// Active returns the signals of the alerts firing at at.
func (r *Replay) Active(at time.Time) []detect.Signal {
	var out []detect.Signal
	for _, a := range r.episodes {
		if a.StartsAt.Before(at) && (a.EndsAt.IsZero() || !a.EndsAt.Before(at)) {
			out = append(out, Signal(r.mapping, Alert{Fingerprint: a.Fingerprint, Labels: a.Labels, Annotations: a.Annotations, StartsAt: a.StartsAt, JoinOnly: a.JoinOnly}))
		}
	}
	return out
}

// Rule is an alerting rule as the metrics store's rules API gives it: the alerts it fires carry its labels, and its
// annotations are templates of theirs.
type Rule struct {
	Name        string
	Labels      map[string]string
	Annotations map[string]string
}

// templateRE finds Prometheus's template expressions in an annotation: {{ $labels.x }}, {{ .Labels.x }}, and the
// others, such as {{ $value | humanize }}, which a replay can't render.
var (
	templateRE = regexp.MustCompile(`{{-?\s*(.*?)\s*-?}}`)
	labelRE    = regexp.MustCompile(`^(?:\$labels|\.Labels)\.([A-Za-z_][A-Za-z0-9_]*)$`)
)

// Annotate gives each episode the annotations of the first rule named as its alert whose labels it carries, rendered
// with its labels, as Alertmanager would have sent them: ALERTS has labels only. A value the replay can't know, such
// as the rule's $value, becomes "?".
func Annotate(episodes []Alert, rules []Rule) {
	for i := range episodes {
		a := &episodes[i]
		for _, r := range rules {
			if r.Name != a.Name() || !subset(r.Labels, a.Labels) {
				continue
			}
			a.Annotations = map[string]string{}
			for k, v := range r.Annotations {
				a.Annotations[k] = templateRE.ReplaceAllStringFunc(v, func(t string) string {
					if m := labelRE.FindStringSubmatch(templateRE.FindStringSubmatch(t)[1]); m != nil {
						return a.Labels[m[1]]
					}
					return "?"
				})
			}
			break
		}
	}
}

func subset(a, b map[string]string) bool {
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// Len is how many episodes the replay holds.
func (r *Replay) Len() int { return len(r.episodes) }
