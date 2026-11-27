package metricml

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unique"
)

// NameLabel is one of the labels that tell a series from the other series of its family on its entity, such as a
// sensor's name: data from the stack, to show as text only.
type NameLabel struct {
	Label string `json:"label"`
	Value string `json:"value"`
}

// nameOf returns the labels that tell s from the other series of its family on its entity, which share its shard.
func (d *Detector) nameOf(s *series) []NameLabel { return nameAmong(s, d.shards[s.shard]) }

// nameAmong returns the labels whose values differ between s and the other series of its group among others: those
// with "name" in their name first, such as friendly_name, then by name. The entity's own labels and those s lacks
// are left out; a series alone in its group has none.
func nameAmong(s *series, others []*series) []NameLabel {
	skip := s.entity.Value().Labels()
	own := map[unique.Handle[string]]unique.Handle[string]{}
	for _, l := range s.labels {
		if n := l.name.Value(); n != "__name__" && skip[n] == "" {
			own[l.name] = l.value
		}
	}
	differ := map[unique.Handle[string]]bool{}
	siblings := 0
	for _, o := range others {
		if o == s || o.group != s.group {
			continue
		}
		siblings++
		shared := 0
		for _, l := range o.labels {
			v, ok := own[l.name]
			if !ok {
				continue
			}
			shared++
			if v != l.value {
				differ[l.name] = true
			}
		}
		if shared < len(own) {
			// Some of s's labels aren't o's at all: those tell them apart too.
			for n := range own {
				if !differ[n] && o.labels.get(n.Value()) == "" {
					differ[n] = true
				}
			}
		}
	}
	if siblings == 0 || len(differ) == 0 {
		return nil
	}
	out := make([]NameLabel, 0, len(differ))
	for n := range differ {
		out = append(out, NameLabel{Label: n.Value(), Value: own[n].Value()})
	}
	named := func(l NameLabel) int {
		if strings.Contains(strings.ToLower(l.Label), "name") {
			return 0
		}
		return 1
	}
	slices.SortFunc(out, func(a, b NameLabel) int {
		return cmp.Or(cmp.Compare(named(a), named(b)), strings.Compare(a.Label, b.Label))
	})
	return out
}

// maxNameLabels is how many of a series' name labels a signal's summary gives, and maxNameValue how long each value
// may be there.
const (
	maxNameLabels = 3
	maxNameValue  = 40
)

// nameText writes a series' name labels for a signal's summary, such as name=Freezer mac=F48A9E7D8181: the first
// few, each value cut short when long.
func nameText(n []NameLabel) string {
	parts := make([]string, 0, min(len(n), maxNameLabels))
	for _, l := range n[:min(len(n), maxNameLabels)] {
		v := l.Value
		if r := []rune(v); len(r) > maxNameValue {
			v = string(r[:maxNameValue-1]) + "…"
		}
		parts = append(parts, l.Label+"="+labelValue(v))
	}
	return strings.Join(parts, " ")
}

// labelValue writes v as a label's value for the LLM: bare when it's a plain word, quoted otherwise, so that where a
// value ends is never in doubt, for the model nor for redact's masks of labels.
func labelValue(v string) string {
	plain := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("_.:-", r) }
	if v != "" && strings.IndexFunc(v, func(r rune) bool { return !plain(r) }) < 0 {
		return v
	}
	return strconv.Quote(v)
}
