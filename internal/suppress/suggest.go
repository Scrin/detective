package suppress

import (
	"cmp"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/finding"
)

// Suggestions come from the last SuggestDays of findings; a suggested rule works for SuggestUntil days, and one
// ending within EndingWithin is about to end.
const (
	SuggestDays  = 30
	SuggestUntil = 30
	EndingWithin = 7 * 24 * time.Hour
	// SuggestAt is how many findings of a problem marked noise suggest a rule for it.
	SuggestAt = 2
)

// Report is the suppression rules with what each held back lately, the rules people's feedback suggests, and the
// problems one more noise label would suggest a rule for.
type Report struct {
	Days        int          `json:"days"`
	Rules       []RuleState  `json:"rules"`
	Suggestions []Suggestion `json:"suggestions"`
	Almost      []Almost     `json:"almost"`
}

// RuleState is a rule from the configuration, whether it works, and what it held back in the report's days.
type RuleState struct {
	Name     string    `json:"name"`
	Action   string    `json:"action"`
	Covers   string    `json:"covers"`
	Reason   string    `json:"reason"`
	Until    string    `json:"until"`
	End      time.Time `json:"end"`
	Critical bool      `json:"critical,omitempty"`
	// State is working, ending (within EndingWithin) or ended.
	State string `json:"state"`
	// Candidates counts the candidates it held back; Quieted, the findings it kept from notifying; Last is when it last
	// held one back.
	Candidates int       `json:"candidates"`
	Quieted    int       `json:"quieted"`
	Last       time.Time `json:"last,omitzero"`
}

// Suggestion is what people's feedback suggests for a problem with at least two findings marked noise and none
// useful or of the wrong cause: the narrowest rules that hold back its candidates marked noise, as YAML to add to the
// configuration.
type Suggestion struct {
	// Problem is the problem's key; Fingerprints, its findings' fingerprints, to find it elsewhere.
	Problem      string   `json:"problem"`
	Fingerprints []string `json:"fingerprints"`
	Title        string   `json:"title"`
	// Rules are the rules to add, the problem's own signal's first. A candidate is held back only when every signal
	// of it matches a rule, so a signal that joined the problem's candidates needs a rule too, unless a working one
	// matches it already: an alongside rule, which holds it back only next to the problem's own signal, never alone,
	// and doesn't mark it as known noise, since people judged the problem, not it.
	Rules []SuggestedRule `json:"rules"`
	// Existing names the working rules that match some of the candidates' signals already.
	Existing []string `json:"existing,omitempty"`
	Action   string   `json:"action"`
	// Critical counts the candidates marked noise that were critical: a rule holds one back only with critical: true,
	// which a suggestion leaves for a person to add.
	Critical int    `json:"critical,omitempty"`
	YAML     string `json:"yaml"`
	// Findings are the problem's findings in the report's days, newest first, with their feedback.
	Findings []Evidence `json:"findings"`
}

// SuggestedRule is one rule of a suggestion: its name and what it covers, in words.
type SuggestedRule struct {
	Name      string `json:"name"`
	Covers    string `json:"covers"`
	Alongside bool   `json:"alongside,omitempty"`
}

// Evidence is a finding behind a suggestion.
type Evidence struct {
	ShortID  string    `json:"short_id"`
	Start    time.Time `json:"start"`
	Verdict  string    `json:"verdict"`
	Title    string    `json:"title"`
	Feedback string    `json:"feedback,omitempty"`
	Note     string    `json:"note,omitempty"`
}

// Almost is a problem with one finding marked noise and none useful or of the wrong cause: one more noise label
// suggests a rule for it.
type Almost struct {
	Problem      string   `json:"problem"`
	Fingerprints []string `json:"fingerprints"`
	Title        string   `json:"title"`
	ShortID      string   `json:"short_id"`
}

// Rule states.
const (
	StateWorking = "working"
	StateEnding  = "ending"
	StateEnded   = "ended"
)

// Suggest builds the report at now from the findings and candidates of the last SuggestDays, under the rules cfg
// configures; loc is where a suggested rule's end is a date.
func Suggest(cfg []config.Suppress, findings []finding.Finding, candidates []correlate.Candidate, now time.Time, loc *time.Location) Report {
	rs := New(cfg)
	rep := Report{Days: SuggestDays, Rules: []RuleState{}, Suggestions: []Suggestion{}, Almost: []Almost{}}
	byID := make(map[string]correlate.Candidate, len(candidates))
	for _, c := range candidates {
		byID[c.ID] = c
	}
	for _, r := range cfg {
		st := RuleState{
			Name: r.Name, Action: r.Action, Covers: r.Covers(), Reason: r.Reason, Until: r.Until, End: r.End, Critical: r.Critical,
			State: StateWorking,
		}
		switch left := r.End.Sub(now); {
		case left <= 0:
			st.State = StateEnded
		case left <= EndingWithin:
			st.State = StateEnding
		}
		for _, c := range candidates {
			if c.Suppressed != nil && c.Suppressed.Rule == r.Name {
				st.Candidates++
				st.Last = later(st.Last, c.Start)
			}
		}
		for _, f := range findings {
			if f.Suppressed != nil && f.Suppressed.Rule == r.Name {
				st.Quieted++
			}
		}
		rep.Rules = append(rep.Rules, st)
	}

	// The findings of each problem, the same signal on the same thing by any detector, newest first.
	problems := map[string][]finding.Finding{}
	for _, f := range findings {
		key := slices.Min(correlate.Related(f.Fingerprint))
		problems[key] = append(problems[key], f)
	}
	// Suggested names differ from the configured ones and each other's, so suggestions can be added together.
	taken := map[string]bool{}
	for _, r := range cfg {
		taken[r.Name] = true
	}
	for _, key := range slices.Sorted(maps.Keys(problems)) {
		fs := problems[key]
		slices.SortFunc(fs, func(a, b finding.Finding) int { return b.Start.Compare(a.Start) })
		var noise []finding.Finding
		blocked := false
		for _, f := range fs {
			switch f.Feedback {
			case finding.Noise:
				noise = append(noise, f)
			case finding.Useful, finding.WrongCause:
				blocked = true // the problem was real at least once
			}
		}
		if blocked || len(noise) == 0 {
			continue
		}
		// The signals of the candidates marked noise that no working rule matches yet, the newest candidate's first, its
		// opener first of all: an opener needs a rule by itself, a signal that joined it any rule. None left means
		// working rules hold back every one of them already (or would, but for critical: true), or their candidates
		// are gone.
		var needed []need
		var existing []string
		critical := 0
		for _, f := range noise {
			c, ok := byID[f.ID]
			if !ok {
				continue
			}
			if c.Critical {
				critical++
			}
			for i, sig := range c.Signals {
				if sig.JoinOnly {
					continue
				}
				r := rs.Covering(sig, now)
				if i == 0 {
					r = rs.Signal(sig, now)
				}
				switch {
				case r != nil:
					if !slices.Contains(existing, r.Name) {
						existing = append(existing, r.Name)
					}
				default:
					needed = append(needed, need{sig, i > 0})
				}
			}
		}
		if len(needed) == 0 {
			continue
		}
		var fps []string
		for _, f := range fs {
			if !slices.Contains(fps, f.Fingerprint) {
				fps = append(fps, f.Fingerprint)
			}
		}
		if len(noise) < SuggestAt {
			rep.Almost = append(rep.Almost, Almost{Problem: key, Fingerprints: fps, Title: noise[0].Verdict.Title, ShortID: noise[0].Short()})
			continue
		}
		rules := suggestRules(needed, noise, fs, now, loc, taken)
		s := Suggestion{
			Problem: key, Fingerprints: fps, Title: noise[0].Verdict.Title, Existing: existing, Action: rules[0].Action, Critical: critical,
			YAML: yamlOf(rules),
		}
		for _, r := range rules {
			s.Rules = append(s.Rules, SuggestedRule{Name: r.Name, Covers: r.words(), Alongside: r.Alongside})
		}
		for _, f := range fs {
			s.Findings = append(s.Findings, Evidence{
				ShortID: f.Short(), Start: f.Start, Verdict: f.Verdict.Verdict, Title: f.Verdict.Title, Feedback: f.Feedback, Note: f.FeedbackNote,
			})
		}
		rep.Suggestions = append(rep.Suggestions, s)
	}
	slices.SortFunc(rep.Suggestions, func(a, b Suggestion) int {
		return cmp.Or(len(b.Findings)-len(a.Findings), b.Findings[0].Start.Compare(a.Findings[0].Start), strings.Compare(a.Problem, b.Problem))
	})
	slices.SortFunc(rep.Almost, func(a, b Almost) int { return strings.Compare(a.Problem, b.Problem) })
	return rep
}

// suggested is a rule as a suggestion writes it, its fields in the order the configuration reference gives them.
type suggested struct {
	Name      string            `yaml:"name"`
	Template  int               `yaml:"template,omitempty"`
	Signal    *suggestedSignal  `yaml:"signal,omitempty"`
	Entity    map[string]string `yaml:"entity,omitempty"`
	Alongside bool              `yaml:"alongside,omitempty"`
	Action    string            `yaml:"action"`
	Until     string            `yaml:"until"`
	Reason    string            `yaml:"reason"`
}

type suggestedSignal struct {
	Detector string   `yaml:"detector,omitempty"`
	Name     []string `yaml:"name,flow"`
}

// need is a signal a suggestion needs a rule for: alongside when it only joined the problem's candidates.
type need struct {
	sig       detect.Signal
	alongside bool
}

// suggestRules are the narrowest rules that match the needed signals: one for each log template on each entity, and
// one for the other signals on each entity, with their names (and detector, when they share one); those for signals
// that only joined are alongside rules, unless a rule by itself covers them already; the first matches the first
// signal. All are quiet, or skip_triage when every finding of the problem was judged expected, and work for
// SuggestUntil days from now. Their names are new to taken, which gets them.
func suggestRules(needed []need, noise, all []finding.Finding, now time.Time, loc *time.Location, taken map[string]bool) []suggested {
	action := config.SuppressSkipTriage
	if slices.ContainsFunc(all, func(f finding.Finding) bool { return f.Verdict.Verdict != "expected" }) {
		action = config.SuppressQuiet
	}
	ids := make([]string, len(noise))
	for i, f := range noise {
		ids[i] = f.Short()
	}
	reason := fmt.Sprintf("marked noise %d times (%s): %s", len(noise), strings.Join(ids, ", "), noise[0].Verdict.Title)
	until := now.In(loc).AddDate(0, 0, SuggestUntil).Format(time.DateOnly)

	type key struct {
		template  int
		entity    string
		alongside bool
	}
	var out []suggested
	at := map[key]int{}
	// The openers' rules first, so a signal that opened one candidate and joined another gets a rule by itself.
	for _, alongside := range []bool{false, true} {
		for _, n := range needed {
			if n.alongside != alongside {
				continue
			}
			id, isTemplate := templateID(n.sig)
			k := key{id, n.sig.Entity.String(), alongside}
			if alongside {
				if i, ok := at[key{id, k.entity, false}]; ok && out[i].covers(n.sig) {
					continue
				}
			}
			i, seen := at[k]
			if !seen {
				i, at[k] = len(out), len(out)
				r := suggested{Entity: n.sig.Entity.Labels(), Alongside: alongside, Action: action, Until: until, Reason: reason}
				if isTemplate {
					r.Template = id
				} else {
					r.Signal = &suggestedSignal{Detector: n.sig.Detector}
				}
				out = append(out, r)
			}
			if r := &out[i]; r.Signal != nil {
				if r.Signal.Detector != n.sig.Detector {
					r.Signal.Detector = ""
				}
				if !slices.Contains(r.Signal.Name, n.sig.Name) {
					r.Signal.Name = append(r.Signal.Name, n.sig.Name)
				}
			}
		}
	}
	for i := range out {
		name := ruleSlug(out[i])
		for n := 2; taken[name]; n++ {
			name = ruleSlug(out[i]) + "-" + strconv.Itoa(n)
		}
		out[i].Name, taken[name] = name, true
	}
	return out
}

// templateID is a template signal's template ID, from its name: rate/2150 or new/2150.
func templateID(s detect.Signal) (int, bool) {
	if s.Detector != detect.DetectorTemplate {
		return 0, false
	}
	_, id, ok := strings.Cut(s.Name, "/")
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(id)
	return n, err == nil && n > 0
}

var notSlug = regexp.MustCompile(`[^a-z0-9_]+`)

// ruleSlug names a suggested rule after what it matches and where: template-2150-media-repo, node-cpu-dev1.
func ruleSlug(r suggested) string {
	what := ""
	switch {
	case r.Template != 0:
		what = "template-" + strconv.Itoa(r.Template)
	case r.Signal != nil && len(r.Signal.Name) > 0:
		what = r.Signal.Name[0]
	}
	where := ""
	for _, k := range []string{"container_name", "service", "unit", "host", "job"} {
		if v := r.Entity[k]; v != "" {
			where = v
			break
		}
	}
	slug := strings.Trim(notSlug.ReplaceAllString(strings.ToLower(what+"-"+where), "-"), "-_")
	if len(slug) > 48 {
		slug = strings.TrimRight(slug[:48], "-_")
	}
	return cmp.Or(slug, "suggested")
}

// covers says whether the rule, by its template or names, matches the signal of its own key.
func (r suggested) covers(s detect.Signal) bool {
	if r.Signal == nil {
		return true // the template, on the entity, which the key gives
	}
	return (r.Signal.Detector == "" || r.Signal.Detector == s.Detector) && slices.Contains(r.Signal.Name, s.Name)
}

func (r suggested) words() string {
	c := config.Suppress{Template: r.Template, Entity: r.Entity, Alongside: r.Alongside}
	if r.Signal != nil {
		c.Signal = &config.SuppressSignal{Detector: r.Signal.Detector, Name: r.Signal.Name}
	}
	return c.Covers()
}

// yamlOf writes the rules as items of the configuration's suppress list, with their ends quoted, so they stay dates.
func yamlOf(rules []suggested) string {
	b, err := yaml.Marshal(rules)
	if err != nil {
		return ""
	}
	return string(b)
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
