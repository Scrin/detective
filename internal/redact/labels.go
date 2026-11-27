package redact

import (
	"regexp"
	"slices"
	"sort"
	"strings"
)

// labelMask finds where the values of the labels it was made for are written: in a selector or a list of labels
// (name="v", name=~"v", name!="v", name=v) and in JSON ("name": "v"). The value itself, quoted or not, is read by
// hand from the match's end, as a regular expression can't tell where an unquoted one stops. A label masked in some
// jobs only is masked where the text gives one of them as the value's job, or gives none.
type labelMask struct {
	re *regexp.Regexp
	// jobs are each label's jobs; nil for every job.
	jobs map[string][]string
}

// jobRE finds where the job label's value is written as a selector's equality or a JSON key; group 1 is a JSON key's.
var jobRE = regexp.MustCompile(`"(job)"\s*:\s*|\bjob\s*=\s*`)

func newLabelMask(jobs map[string][]string) *labelMask {
	if len(jobs) == 0 {
		return nil
	}
	names := make([]string, 0, len(jobs))
	for n := range jobs {
		names = append(names, regexp.QuoteMeta(n))
	}
	sort.Strings(names)
	alt := strings.Join(names, "|")
	// Group 1 is a JSON key's name, group 2 a label's; the match ends where the value starts.
	return &labelMask{jobs: jobs, re: regexp.MustCompile(`"(` + alt + `)"\s*:\s*|\b(` + alt + `)\s*(?:=~|!~|!=|=)\s*`)}
}

// masks reports whether the label's value is masked in job; one whose job isn't known ("") is when the label is
// masked in any.
func (m *labelMask) masks(name, job string) bool {
	jobs, ok := m.jobs[name]
	return ok && (len(jobs) == 0 || job == "" || slices.Contains(jobs, job))
}

// jobNear returns the job of the value at i as the text gives it: the job label in the set of labels around i, in
// braces, or else on i's line; "" when it gives none.
func jobNear(s string, i int) string {
	lo := strings.LastIndexByte(s[:i], '\n') + 1
	hi := len(s)
	if n := strings.IndexByte(s[i:], '\n'); n >= 0 {
		hi = i + n
	}
	if open, closing := bracesAround(s, i, lo, hi); open >= 0 {
		lo, hi = open, closing+1
	}
	part := s[lo:hi]
	for _, at := range jobRE.FindAllStringSubmatchIndex(part, -1) {
		if at[1] < len(part) && part[at[1]] == '~' {
			continue // job=~ says which jobs could match, not which this is
		}
		if _, _, v := valueAt(part, at[1], at[2] >= 0); v != "" {
			return v
		}
	}
	return ""
}

// bracesAround returns where the braces that enclose i between lo and hi open and close; -1s when none do.
func bracesAround(s string, i, lo, hi int) (open, closing int) {
	open = -1
	for j, depth := i-1, 0; j >= lo && open < 0; j-- {
		switch s[j] {
		case '}':
			depth++
		case '{':
			if depth == 0 {
				open = j
			}
			depth--
		}
	}
	if open < 0 {
		return -1, -1
	}
	for j, depth := i, 0; j < hi; j++ {
		switch s[j] {
		case '{':
			depth++
		case '}':
			if depth == 0 {
				return open, j
			}
			depth--
		}
	}
	return -1, -1
}

// unquotedEnd are what end an unquoted value: the space or punctuation between labels, and what closes a list of
// them. A value with any of them in it is written quoted by whatever writes it for the LLM.
const unquotedEnd = " \t\r\n/,;&|(){}[]<>\"'`="

// mask returns s with each value of the labels replaced by placeholder(label, value).
func (m *labelMask) mask(s string, placeholder func(name, value string) string) string {
	matches := m.re.FindAllStringSubmatchIndex(s, -1)
	if len(matches) == 0 {
		return s
	}
	var b strings.Builder
	last := 0
	for _, at := range matches {
		if at[0] < last {
			continue // inside a value already masked
		}
		name := ""
		switch {
		case at[2] >= 0:
			name = s[at[2]:at[3]]
		case at[0] > 0 && strings.IndexByte(".-:", s[at[0]-1]) >= 0:
			continue // the end of a longer name, such as k8s.pod.name
		default:
			name = s[at[4]:at[5]]
		}
		start, end, inner := valueAt(s, at[1], at[2] >= 0)
		if inner == "" || start == at[1] && at[1] > 0 && strings.IndexByte(" \t\r\n", s[at[1]-1]) >= 0 {
			continue // nothing there, or an unquoted value after a space: the next word, not this label's value
		}
		if !m.masks(name, jobNear(s, at[0])) {
			continue // a job the label isn't masked in
		}
		b.WriteString(s[last:start])
		b.WriteString(placeholder(name, inner))
		last = end
	}
	b.WriteString(s[last:])
	return b.String()
}

// valueAt finds the value that starts at i: inside its quotes when it's quoted, or up to the first of unquotedEnd.
// It returns the span to replace and the value as written there; none when a JSON key's value isn't a string.
func valueAt(s string, i int, jsonKey bool) (start, end int, value string) {
	if i >= len(s) {
		return i, i, ""
	}
	if q := s[i]; q == '"' || q == '\'' || q == '`' {
		j := i + 1
		for j < len(s) && s[j] != q {
			if s[j] == '\\' && q != '`' {
				j++
			}
			j++
		}
		if j >= len(s) {
			return i, i, "" // unclosed: leave it
		}
		return i + 1, j, s[i+1 : j]
	}
	if jsonKey {
		return i, i, ""
	}
	j := i
	for j < len(s) && strings.IndexByte(unquotedEnd, s[j]) < 0 {
		j++
	}
	return i, j, s[i:j]
}
