package metricml

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Selector is a series selector as metricml.selectors gives it, such as {job="node", __name__=~"node_cpu_.+"}: the
// series whose labels meet all its matchers, a label a series doesn't have counting as "", as in PromQL. Push takes
// only the series a selector matches, so Prometheus may send more.
type Selector struct{ matchers []matcher }

type matcher struct {
	name, op, value string
	re              *regexp.Regexp
}

// ParseSelector reads a plain selector: an optional metric name, then matchers in braces with =, !=, =~ or !~ and a
// double-, single- or back-quoted value. Regular expressions are anchored, as in PromQL.
func ParseSelector(s string) (Selector, error) {
	p := selParser{s: strings.TrimSpace(s)}
	sel, err := p.parse()
	if err != nil {
		return Selector{}, fmt.Errorf("selector %s: %w", s, err)
	}
	return sel, nil
}

// Matches reports whether a series with labels meets every matcher.
func (s Selector) Matches(labels map[string]string) bool {
	for _, m := range s.matchers {
		v := labels[m.name]
		var ok bool
		switch m.op {
		case "=":
			ok = v == m.value
		case "!=":
			ok = v != m.value
		case "=~":
			ok = m.re.MatchString(v)
		default:
			ok = !m.re.MatchString(v)
		}
		if !ok {
			return false
		}
	}
	return true
}

type selParser struct {
	s string
	i int
}

func (p *selParser) parse() (Selector, error) {
	var sel Selector
	if name := p.ident(true); name != "" {
		sel.matchers = append(sel.matchers, matcher{name: "__name__", op: "=", value: name})
	}
	p.space()
	if p.i == len(p.s) {
		if len(sel.matchers) == 0 {
			return sel, fmt.Errorf("empty")
		}
		return sel, nil
	}
	if p.s[p.i] != '{' {
		return sel, fmt.Errorf("want { at %d", p.i)
	}
	p.i++
	for {
		p.space()
		if p.i < len(p.s) && p.s[p.i] == '}' {
			p.i++
			break
		}
		name := p.ident(false)
		if name == "" {
			return sel, fmt.Errorf("want a label name at %d", p.i)
		}
		p.space()
		op := ""
		for _, o := range []string{"=~", "!~", "!=", "="} {
			if strings.HasPrefix(p.s[p.i:], o) {
				op = o
				break
			}
		}
		if op == "" {
			return sel, fmt.Errorf("want =, !=, =~ or !~ after %s", name)
		}
		p.i += len(op)
		p.space()
		value, err := p.quoted()
		if err != nil {
			return sel, fmt.Errorf("the value of %s: %w", name, err)
		}
		m := matcher{name: name, op: op, value: value}
		if op == "=~" || op == "!~" {
			if m.re, err = regexp.Compile("^(?:" + value + ")$"); err != nil {
				return sel, fmt.Errorf("the regular expression of %s: %w", name, err)
			}
		}
		sel.matchers = append(sel.matchers, m)
		p.space()
		if p.i < len(p.s) && p.s[p.i] == ',' {
			p.i++
			continue
		}
		p.space()
		if p.i < len(p.s) && p.s[p.i] == '}' {
			p.i++
			break
		}
		return sel, fmt.Errorf("want , or } at %d", p.i)
	}
	p.space()
	if p.i != len(p.s) {
		return sel, fmt.Errorf("unexpected %q after the selector", p.s[p.i:])
	}
	return sel, nil
}

func (p *selParser) space() {
	for p.i < len(p.s) && strings.ContainsRune(" \t\n\r", rune(p.s[p.i])) {
		p.i++
	}
}

// ident reads a label name, or a metric name, which may also have colons.
func (p *selParser) ident(metric bool) string {
	start := p.i
	for p.i < len(p.s) {
		c := p.s[p.i]
		letter := c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || metric && c == ':'
		if !letter && (p.i == start || c < '0' || c > '9') {
			break
		}
		p.i++
	}
	return p.s[start:p.i]
}

// quoted reads a quoted string: back-quoted as it is, double- or single-quoted with Go's escapes.
func (p *selParser) quoted() (string, error) {
	if p.i >= len(p.s) {
		return "", fmt.Errorf("want a quoted string")
	}
	q := p.s[p.i]
	if q != '"' && q != '\'' && q != '`' {
		return "", fmt.Errorf("want a quoted string")
	}
	end := p.i + 1
	for ; end < len(p.s) && p.s[end] != q; end++ {
		if p.s[end] == '\\' && q != '`' {
			end++
		}
	}
	if end >= len(p.s) {
		return "", fmt.Errorf("an unterminated string")
	}
	raw := p.s[p.i+1 : end]
	p.i = end + 1
	switch q {
	case '`':
		return raw, nil
	case '\'':
		raw = strings.ReplaceAll(strings.ReplaceAll(raw, `\'`, `'`), `"`, `\"`)
	}
	return strconv.Unquote(`"` + raw + `"`)
}
