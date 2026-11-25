package metricml

import (
	"slices"
	"strings"
	"unique"
)

// labels are a series' labels, sorted by name. Each name and value is a handle to one copy of its string, shared by
// every series that has it, so a label takes 16 bytes, and a job's, a host's or a metric's name is kept once rather
// than once a series; a string no series holds any more is freed.
type labels []label

type label struct{ name, value unique.Handle[string] }

// makeLabels returns m's labels, with the metric's name as name.
func makeLabels(m map[string]string, name unique.Handle[string]) labels {
	out := make(labels, 0, len(m)+1)
	for k, v := range m {
		if k != "__name__" {
			out = append(out, label{unique.Make(k), unique.Make(v)})
		}
	}
	out = append(out, label{unique.Make("__name__"), name})
	slices.SortFunc(out, func(a, b label) int { return strings.Compare(a.name.Value(), b.name.Value()) })
	return out
}

// get returns the label name's value, or "" when there's none.
func (ls labels) get(name string) string {
	for _, l := range ls {
		if l.name.Value() == name {
			return l.value.Value()
		}
	}
	return ""
}

// asMap returns the labels as a map, for the views and reports that show them.
func (ls labels) asMap() map[string]string {
	m := make(map[string]string, len(ls))
	for _, l := range ls {
		m[l.name.Value()] = l.value.Value()
	}
	return m
}
