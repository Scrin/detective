// Package suppress matches the configuration's suppression rules against signals and candidates: which candidates
// people have judged not worth their attention again, and how to hold them back.
package suppress

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
)

// Rules are the configuration's suppression rules, ready to match. The zero value and nil match nothing.
type Rules struct {
	rules []rule
}

type rule struct {
	cfg    config.Suppress
	suffix string // "/<id>" for a template rule
	names  map[string]bool
	entity map[string]func(string) bool
}

// New compiles the rules, which the configuration has validated.
func New(rules []config.Suppress) *Rules {
	out := &Rules{}
	for _, c := range rules {
		r := rule{cfg: c, entity: map[string]func(string) bool{}}
		if c.Template != 0 {
			r.suffix = "/" + strconv.Itoa(c.Template)
		}
		if c.Signal != nil {
			r.names = map[string]bool{}
			for _, n := range c.Signal.Name {
				r.names[n] = true
			}
		}
		for k, v := range c.Entity {
			if re, ok := strings.CutPrefix(v, config.RegexPrefix); ok {
				rx := regexp.MustCompile("^(?:" + re + ")$")
				r.entity[k] = rx.MatchString
			} else {
				r.entity[k] = func(s string) bool { return s == v }
			}
		}
		out.rules = append(out.rules, r)
	}
	return out
}

// Len is how many rules there are, active or not.
func (rs *Rules) Len() int {
	if rs == nil {
		return 0
	}
	return len(rs.rules)
}

// Expired returns the rules that ended by now, for the log and `detective check`.
func (rs *Rules) Expired(now time.Time) []config.Suppress {
	if rs == nil {
		return nil
	}
	var out []config.Suppress
	for _, r := range rs.rules {
		if !now.Before(r.cfg.End) {
			out = append(out, r.cfg)
		}
	}
	return out
}

// Signal returns the first rule, in the configuration's order, that matches s by itself and works at now: not an
// alongside rule. It's the rule that marks s as known noise for triage. Nil when none does.
func (rs *Rules) Signal(s detect.Signal, now time.Time) *config.Suppress {
	return rs.first(s, now, false)
}

// Covering returns the first rule that matches s and works at now, an alongside rule too; nil when none does.
func (rs *Rules) Covering(s detect.Signal, now time.Time) *config.Suppress {
	return rs.first(s, now, true)
}

func (rs *Rules) first(s detect.Signal, now time.Time, alongside bool) *config.Suppress {
	if rs == nil {
		return nil
	}
	for i := range rs.rules {
		r := &rs.rules[i]
		if (alongside || !r.cfg.Alongside) && now.Before(r.cfg.End) && r.matches(s) {
			return &r.cfg
		}
	}
	return nil
}

func (r *rule) matches(s detect.Signal) bool {
	switch {
	case r.suffix != "":
		if s.Detector != detect.DetectorTemplate || !strings.HasSuffix(s.Name, r.suffix) {
			return false
		}
	case r.cfg.Signal == nil:
	case r.cfg.Signal.Detector != "" && r.cfg.Signal.Detector != s.Detector:
		return false
	case len(r.names) > 0 && !r.names[s.Name]:
		return false
	}
	if len(r.entity) == 0 {
		return true
	}
	labels := s.Entity.Labels()
	for k, v := range s.Labels {
		if _, ok := labels[k]; !ok {
			labels[k] = v
		}
	}
	for k, match := range r.entity {
		v, ok := labels[k]
		if !ok || !match(v) {
			return false
		}
	}
	return true
}

// Candidate returns the suppression of c at now, or nil. A candidate is suppressed when every signal of it that can
// open a candidate (not join-only) matches a rule, and at least one matches a rule by itself (not an alongside rule),
// so a real problem next to known noise is judged as usual. Of the rules that match, the mildest action wins, quiet
// over skip_triage, so the candidate costs no more attention than the strictest rule allows; among equals, a rule by
// itself over an alongside one, then the one matching its primary signal. A critical candidate is suppressed only
// when that rule says critical.
func (rs *Rules) Candidate(c correlate.Candidate, now time.Time) *correlate.Suppression {
	if rs.Len() == 0 {
		return nil
	}
	primary := c.Primary()
	var chosen *config.Suppress
	choose := func(r *config.Suppress, isPrimary bool) {
		switch {
		case chosen == nil:
			chosen = r
		case (r.Action == config.SuppressQuiet) != (chosen.Action == config.SuppressQuiet):
			if r.Action == config.SuppressQuiet {
				chosen = r
			}
		case r.Alongside != chosen.Alongside:
			if !r.Alongside {
				chosen = r
			}
		case isPrimary:
			chosen = r
		}
	}
	opening, alone := 0, false
	for _, s := range c.Signals {
		if s.JoinOnly {
			continue
		}
		opening++
		r := rs.Signal(s, now)
		if r != nil {
			alone = true
		} else if r = rs.Covering(s, now); r == nil {
			return nil
		}
		choose(r, s.ID == primary.ID && s.Start.Equal(primary.Start))
	}
	if opening == 0 || !alone || chosen == nil || c.Critical && !chosen.Critical {
		return nil
	}
	return &correlate.Suppression{Rule: chosen.Name, Action: chosen.Action, Reason: chosen.Reason}
}
