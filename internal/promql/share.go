package promql

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/common/model"
)

// Share is a query that gives one count as a share of another, as in rate(requests{code="500"}[5m]) /
// rate(requests[5m]): the failed requests out of all of them.
type Share struct {
	// Part and Whole are the queries on the two sides of the division.
	Part, Whole string
	// Window is the time each value counts over.
	Window time.Duration
	// Filtered are the labels some of the query's selectors match on and others don't. Split by one of them, the
	// share is all or nothing in each part, as every request with code="500" failed: it says nothing.
	Filtered []string

	perSecond bool
}

// notCounted are the counters that add up something other than events: time, bytes, or a histogram's values.
var notCounted = regexp.MustCompile(`_(seconds|bytes|joules|sum)(_total)?$`)

// CountShare reads query as a Share. ok is false for anything but one division, outside any parentheses, of two
// rates or two increases of the same counter of events: only then are the two sides counts of the same thing, the one
// within the other.
func CountShare(query string) (Share, bool) {
	var (
		text   strings.Builder
		depth  int
		slash  = -1
		plain  = true
		ranges []string
	)
	idents, ok := scan(query, true, func(s string) {
		switch {
		case s == "(":
			depth++
		case s == ")":
			depth--
		case strings.HasPrefix(s, "["):
			ranges = append(ranges, strings.TrimSpace(s[1:len(s)-1]))
		case depth > 0:
		case s == "/" && slash < 0:
			slash = text.Len()
		case slices.Contains(operators, s), slices.Contains(sides, strings.ToLower(s)):
			plain = false
		}
		text.WriteString(s)
	}, nil)
	if !ok || !plain || slash < 0 || len(ranges) == 0 {
		return Share{}, false
	}
	q := text.String()
	sh := Share{Part: strings.TrimSpace(q[:slash]), Whole: strings.TrimSpace(q[slash+1:])}
	// Each range is a rate's or each an increase's, over the same window: then the window can be any other.
	window, err := model.ParseDuration(ranges[0])
	if err != nil || window <= 0 || slices.ContainsFunc(ranges, func(r string) bool { return r != ranges[0] }) ||
		!strings.Contains(sh.Part, "[") || !strings.Contains(sh.Whole, "[") {
		return Share{}, false
	}
	names := Metrics(query)
	if len(names) != 1 || notCounted.MatchString(names[0]) {
		return Share{}, false
	}
	rates, increases := 0, 0
	for _, id := range idents {
		switch id = strings.ToLower(id); {
		case id == "rate":
			rates++
		case id == "increase":
			increases++
		case !slices.Contains(addedUp, id) && id != strings.ToLower(names[0]):
			return Share{}, false // such as avg, whose value isn't a count
		}
	}
	if rates != len(ranges) && increases != len(ranges) {
		return Share{}, false
	}
	sh.Window, sh.perSecond = time.Duration(window), rates > 0
	sh.Filtered = filteredLabels(query)
	return sh, true
}

// operators are the characters of PromQL's operators and modifiers.
var operators = strings.Split("+-*/%^=!<>@", "")

// sides are the words that, between the two sides of a division, make it other than each series over its own whole.
var sides = []string{"on", "ignoring", "group_left", "group_right", "bool", "offset", "and", "or", "unless", "atan2"}

// addedUp are the words that leave a sum of counts a count.
var addedUp = []string{"sum", "by", "without", "or"}

// Counts returns the queries for how many events each side counted over d, and what to multiply their values by.
func (s Share) Counts(d time.Duration) (part, whole string, times float64) {
	d = d.Round(time.Second)
	over := func(q string) string {
		var b strings.Builder
		_, _ = scan(q, true, func(t string) {
			if strings.HasPrefix(t, "[") {
				t = "[" + model.Duration(d).String() + "]"
			}
			b.WriteString(t)
		}, nil)
		return b.String()
	}
	times = 1
	if s.perSecond {
		times = d.Seconds()
	}
	return over(s.Part), over(s.Whole), times
}

// Matcher is one of a selector's conditions on a label, such as code=~"5..".
type Matcher struct{ Label, Op, Value string }

var matcherRE = regexp.MustCompile(`^([a-zA-Z_][a-zA-Z0-9_]*)(=~|!~|!=|=)(.*)$`)

// Matchers returns the conditions of each of query's selectors, but for the metric's name. Those on quoted label names
// are left out.
func Matchers(query string) [][]Matcher {
	var out [][]Matcher
	_, _ = scan(query, true, nil, func(_, sel, _ string) string {
		ms := []Matcher{}
		for _, m := range splitMatchers(strings.TrimSpace(sel[1 : len(sel)-1])) {
			if p := matcherRE.FindStringSubmatch(m); p != nil && p[1] != "__name__" {
				ms = append(ms, Matcher{p[1], p[2], unquote(p[3])})
			}
		}
		out = append(out, ms)
		return sel
	})
	return out
}

// filteredLabels are the labels some of query's selectors match on, and others don't or otherwise.
func filteredLabels(query string) []string {
	sels := Matchers(query)
	var out []string
	for _, ms := range sels {
		for _, m := range ms {
			if !slices.Contains(out, m.Label) && slices.ContainsFunc(sels, func(o []Matcher) bool { return !slices.Contains(o, m) }) {
				out = append(out, m.Label)
			}
		}
	}
	slices.Sort(out)
	return out
}

// unquote is a matcher's value without its quotes, or as it's written when that can't be read.
func unquote(s string) string {
	if len(s) < 2 {
		return s
	}
	q := s
	if s[0] == '\'' {
		q = `"` + strings.ReplaceAll(s[1:len(s)-1], `"`, `\"`) + `"`
	}
	if v, err := strconv.Unquote(q); err == nil {
		return v
	}
	return s
}
