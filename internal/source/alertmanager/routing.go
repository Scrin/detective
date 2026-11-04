package alertmanager

import (
	"fmt"
	"sort"
	"strings"

	"github.com/prometheus/alertmanager/pkg/labels"
	"github.com/prometheus/common/model"
	"go.yaml.in/yaml/v3"
)

// Routing is the routing tree and receivers of an Alertmanager configuration, enough to tell where an alert would go.
type Routing struct {
	root      *route
	receivers map[string]Receiver
}

// Receiver is a named receiver and the integrations it notifies through.
type Receiver struct {
	Name string
	// Integrations are the configured kinds, such as "email" or "webhook". None means alerts routed here go nowhere.
	Integrations []string
}

type route struct {
	receiver          string
	matchers          labels.Matchers
	continueMatching  bool
	muteTimeIntervals []string
	routes            []*route
}

type rawRoute struct {
	Receiver            string            `yaml:"receiver"`
	Matchers            []string          `yaml:"matchers"`
	Match               map[string]string `yaml:"match"`
	MatchRE             map[string]string `yaml:"match_re"`
	Continue            bool              `yaml:"continue"`
	MuteTimeIntervals   []string          `yaml:"mute_time_intervals"`
	ActiveTimeIntervals []string          `yaml:"active_time_intervals"`
	Routes              []*rawRoute       `yaml:"routes"`
}

// ParseRouting reads the routing tree and receivers from an Alertmanager configuration file.
func ParseRouting(original string) (*Routing, error) {
	var raw struct {
		Route     *rawRoute        `yaml:"route"`
		Receivers []map[string]any `yaml:"receivers"`
	}
	if err := yaml.Unmarshal([]byte(original), &raw); err != nil {
		return nil, err
	}
	if raw.Route == nil {
		return nil, fmt.Errorf("no route in configuration")
	}
	root, err := buildRoute(raw.Route, "")
	if err != nil {
		return nil, err
	}
	r := &Routing{root: root, receivers: map[string]Receiver{}}
	for _, rc := range raw.Receivers {
		name, _ := rc["name"].(string)
		recv := Receiver{Name: name}
		for k, v := range rc {
			if list, ok := v.([]any); ok && strings.HasSuffix(k, "_configs") && len(list) > 0 {
				recv.Integrations = append(recv.Integrations, strings.TrimSuffix(k, "_configs"))
			}
		}
		sort.Strings(recv.Integrations)
		r.receivers[name] = recv
	}
	return r, nil
}

func buildRoute(rr *rawRoute, parentReceiver string) (*route, error) {
	r := &route{receiver: rr.Receiver, continueMatching: rr.Continue, muteTimeIntervals: rr.MuteTimeIntervals}
	if r.receiver == "" {
		r.receiver = parentReceiver
	}
	for _, s := range rr.Matchers {
		ms, err := labels.ParseMatchers(s)
		if err != nil {
			return nil, fmt.Errorf("matcher %q: %w", s, err)
		}
		r.matchers = append(r.matchers, ms...)
	}
	for name, v := range rr.Match {
		m, err := labels.NewMatcher(labels.MatchEqual, name, v)
		if err != nil {
			return nil, err
		}
		r.matchers = append(r.matchers, m)
	}
	for name, v := range rr.MatchRE {
		m, err := labels.NewMatcher(labels.MatchRegexp, name, v)
		if err != nil {
			return nil, fmt.Errorf("match_re %s: %w", name, err)
		}
		r.matchers = append(r.matchers, m)
	}
	for _, child := range rr.Routes {
		c, err := buildRoute(child, r.receiver)
		if err != nil {
			return nil, err
		}
		r.routes = append(r.routes, c)
	}
	return r, nil
}

// Destination is a receiver an alert is routed to.
type Destination struct {
	Receiver
	// Known is false when the route names a receiver the configuration doesn't define.
	Known bool
	// MuteTimeIntervals mute this route at times.
	MuteTimeIntervals []string
}

// Route returns the receivers an alert with lset would be sent to, in the order Alertmanager evaluates them.
func (r *Routing) Route(lset model.LabelSet) []Destination {
	var out []Destination
	for _, m := range r.root.match(lset) {
		recv, ok := r.receivers[m.receiver]
		if !ok {
			recv = Receiver{Name: m.receiver}
		}
		out = append(out, Destination{Receiver: recv, Known: ok, MuteTimeIntervals: m.muteTimeIntervals})
	}
	return out
}

// match follows Alertmanager's dispatch: the first matching child wins unless it sets continue,
// and a route with no matching children matches itself.
func (r *route) match(lset model.LabelSet) []*route {
	if !r.matchers.Matches(lset) {
		return nil
	}
	var all []*route
	for _, c := range r.routes {
		m := c.match(lset)
		all = append(all, m...)
		if m != nil && !c.continueMatching {
			break
		}
	}
	if len(all) == 0 {
		all = append(all, r)
	}
	return all
}
