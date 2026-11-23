package config

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Suppress is a suppression rule: the candidates made only of signals it matches stop costing attention. It matches
// a log template by its ID, or a signal by its detector and name, either on the entities whose labels match Entity;
// or, with Entity and no template or names, every signal (of Signal's detector, if it gives one) on those entities.
// An Alongside rule matches its signals only next to a signal a rule without Alongside matches, in the same
// candidate: for signals that joined a problem judged noise, never judged alone. Quiet candidates are judged as usual
// and never notify; SkipTriage ones aren't judged at all. A rule works until its Until, and a critical candidate only
// when Critical says so.
type Suppress struct {
	Name      string            `yaml:"name"`
	Template  int               `yaml:"template"`
	Signal    *SuppressSignal   `yaml:"signal"`
	Entity    map[string]string `yaml:"entity"`
	Alongside bool              `yaml:"alongside"`
	Action    string            `yaml:"action"`
	Until     string            `yaml:"until"`
	Reason    string            `yaml:"reason"`
	Critical  bool              `yaml:"critical"`

	// End is when the rule stops working: the start of the day after Until, in the configured time zone, or Until's
	// own instant when it gives one.
	End time.Time `yaml:"-"`
}

// SuppressSignal names the signals a rule matches: the detector's, if it gives one, of any of the names, or of any
// name when it gives none.
type SuppressSignal struct {
	Detector string   `yaml:"detector"`
	Name     []string `yaml:"name"`
}

// UnmarshalYAML takes name as one name or a list of them.
func (s *SuppressSignal) UnmarshalYAML(unmarshal func(any) error) error {
	var raw struct {
		Detector string `yaml:"detector"`
		Name     any    `yaml:"name"`
	}
	if err := unmarshal(&raw); err != nil {
		return err
	}
	s.Detector = raw.Detector
	switch v := raw.Name.(type) {
	case nil:
	case string:
		s.Name = []string{v}
	case []any:
		for _, n := range v {
			str, ok := n.(string)
			if !ok {
				return fmt.Errorf("signal.name: %v isn't a signal's name", n)
			}
			s.Name = append(s.Name, str)
		}
	default:
		return fmt.Errorf("signal.name: %v isn't a name or a list of them", v)
	}
	return nil
}

// The actions of a suppression rule.
const (
	SuppressQuiet      = "quiet"
	SuppressSkipTriage = "skip_triage"
)

// RegexPrefix starts an entity label's value that's a regular expression, anchored, instead of the exact value.
const RegexPrefix = "=~"

var ruleName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// validateSuppress checks the rules and works out each one's End in loc.
func validateSuppress(rules []Suppress, loc *time.Location) error {
	var errs []error
	seen := map[string]bool{}
	for i := range rules {
		r := &rules[i]
		bad := func(format string, args ...any) {
			errs = append(errs, fmt.Errorf("%s: "+format, append([]any{cmp.Or(r.Name, fmt.Sprintf("[%d]", i))}, args...)...))
		}
		switch {
		case !ruleName.MatchString(r.Name):
			bad("name must be lower case letters, digits, - and _, such as media-proxy-noise")
		case seen[r.Name]:
			bad("the name is used twice")
		}
		seen[r.Name] = true
		switch {
		case r.Template != 0 && r.Signal != nil:
			bad("give template or signal, not both")
		case r.Template < 0:
			bad("template %d isn't a log template's ID", r.Template)
		case r.Template == 0 && (r.Signal == nil || len(r.Signal.Name) == 0) && len(r.Entity) == 0:
			bad("give template, a log template's ID; signal.name, a signal's names; or entity, the labels of what the " +
				"rule covers: a rule that names none of them would hold back everything")
		}
		for k, v := range r.Entity {
			if re, ok := strings.CutPrefix(v, RegexPrefix); ok {
				if _, err := regexp.Compile("^(?:" + re + ")$"); err != nil {
					bad("entity.%s: %v", k, err)
				}
			}
		}
		if r.Action != SuppressQuiet && r.Action != SuppressSkipTriage {
			bad("action %q: want quiet (judged, never notifies) or skip_triage (not judged at all)", r.Action)
		}
		if strings.TrimSpace(r.Reason) == "" {
			bad("reason is required: why the rule is there, for whoever reads it next")
		}
		switch end, err := ruleEnd(r.Until, loc); {
		case r.Until == "":
			bad("until is required: the date the rule ends, such as a month ahead; a rule that never ends hides problems for good")
		case err != nil:
			bad("until %q: want a date such as 2026-12-31, or a time in RFC 3339", r.Until)
		default:
			r.End = end
		}
	}
	return errors.Join(errs...)
}

// Covers says in words what the rule matches, such as "every signal on host=dev1", for `detective check`.
func (r Suppress) Covers() string {
	if r.Alongside {
		return r.covers() + ", only alongside another rule's signals"
	}
	return r.covers()
}

func (r Suppress) covers() string {
	var what string
	switch {
	case r.Template != 0:
		what = fmt.Sprintf("log template %d", r.Template)
	case r.Signal != nil && len(r.Signal.Name) > 0:
		what = strings.Join(r.Signal.Name, ", ")
		if r.Signal.Detector != "" {
			what = r.Signal.Detector + "'s " + what
		}
	case r.Signal != nil && r.Signal.Detector != "":
		what = "every " + r.Signal.Detector + " signal"
	default:
		what = "every signal"
	}
	if len(r.Entity) == 0 {
		return what + ", anywhere"
	}
	pairs := make([]string, 0, len(r.Entity))
	for k, v := range r.Entity {
		pairs = append(pairs, k+"="+v)
	}
	slices.Sort(pairs)
	return what + " on " + strings.Join(pairs, ", ")
}

// ruleEnd is when a rule with until ends: the day after a date, in loc, or a time's own instant.
func ruleEnd(until string, loc *time.Location) (time.Time, error) {
	if loc == nil {
		loc = time.UTC
	}
	if d, err := time.ParseInLocation(time.DateOnly, until, loc); err == nil {
		return d.AddDate(0, 0, 1), nil
	}
	return time.Parse(time.RFC3339, until)
}
