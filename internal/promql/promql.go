// Package promql reads and edits PromQL and LogQL as text, without a parser: it finds selectors and adds label
// matchers to them, enough to narrow a query to one series. It understands strings, comments, ranges, label lists
// and keywords; anything it can't read is left as it was.
package promql

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// A signal's query covers every series a detector watches, and the signal is one of them. Narrowing the query to the
// signal's labels gives that one series. Matchers are added to each selector, which keeps the query as
// readable as it was. That's exact only when every selector's series carry the signal's labels: a join with
// group_left or group_right takes labels from one side, and label_replace, label_join, count_values and info make
// new ones. A PromQL query with any of those gets an exact filter after it instead. LogQL gets the entity's labels,
// which are stream labels, in its stream selectors.

// labelName is a label name that needs no quoting in a selector.
var labelName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// labelMaking are the PromQL words after which a query's output can carry labels its selectors don't have.
var labelMaking = []string{"group_left", "group_right", "label_replace", "label_join", "count_values", "info"}

// promKeywords are PromQL words that are never metric names: aggregations, operators and modifiers.
var promKeywords = []string{
	"sum", "avg", "min", "max", "count", "stddev", "stdvar", "topk", "bottomk", "quantile", "count_values", "group",
	"limitk", "limit_ratio", "and", "or", "unless", "atan2", "bool", "offset", "inf", "nan",
}

// plainWords are the PromQL aggregations that give a value for as long as any of their series has one, and the words
// that say by which labels.
var plainWords = []string{"sum", "avg", "min", "max", "count", "group", "by", "without"}

// labelLists are the PromQL words followed by a list of label names in parentheses.
var labelLists = []string{"by", "without", "on", "ignoring", "group_left", "group_right"}

// Narrow returns query limited to the series with labels. ok is false when it can't be, and query comes back
// unchanged.
func Narrow(query string, labels map[string]string) (string, bool) {
	ms, ok := matchers(labels)
	if !ok || len(ms) == 0 {
		return query, false
	}
	idents, ok := scan(query, true, nil, nil)
	if !ok {
		return query, false
	}
	for _, id := range idents {
		if slices.Contains(labelMaking, strings.ToLower(id)) {
			return filterPromQL(query, labels), true
		}
	}
	return addToSelectors(query, true, ms)
}

// NarrowLogQL returns query with the stream labels added to each stream selector. ok is false when it can't be,
// and query comes back unchanged.
func NarrowLogQL(query string, streams map[string]string) (string, bool) {
	ms, ok := matchers(streams)
	if !ok || len(ms) == 0 {
		return query, false
	}
	return addToSelectors(query, false, ms)
}

// addToSelectors adds ms to every selector in query. ok is false when query has none or can't be read, and query
// comes back unchanged.
func addToSelectors(query string, promql bool, ms []string) (string, bool) {
	var (
		out strings.Builder
		n   int
	)
	_, ok := scan(query, promql, func(s string) { out.WriteString(s) }, func(name, sel, _ string) string {
		n++
		return withMatchers(name, sel, ms)
	})
	if !ok || n == 0 {
		return query, false
	}
	return out.String(), true
}

// Selectors returns each vector selector in a PromQL query once, with labels' matchers added, such as
// up{job="node", host="web1"}: what to match to list the series a query reads for those labels. ok is false when
// the query can't be read or has none.
func Selectors(query string, labels map[string]string) ([]string, bool) {
	ms, ok := matchers(labels)
	if !ok {
		return nil, false
	}
	var out []string
	_, ok = scan(query, true, nil, func(name, sel, _ string) string {
		s := withMatchers(name, sel, ms)
		if s == "{}" {
			s = ""
		}
		if s = name + s; s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
		return sel
	})
	if !ok || len(out) == 0 {
		return nil, false
	}
	return out, true
}

// ReadsLogs tells whether query, given as PromQL, is a log query: a selector that names no metric has a range, as in
// rate({job="api"}[5m]), or a log filter, as in {job="api"} |= "error". A metrics store refuses a filter, and for such
// a range it would read every metric with those labels.
func ReadsLogs(query string) bool {
	logs := false
	// A query that can't be read to its end may still show it.
	_, _ = scan(query, true, nil, func(name, sel, rest string) string {
		if _, named := metricName(name, sel); !named {
			rest = strings.TrimSpace(rest)
			equals, filter := strings.CutPrefix(rest, "!=")
			logs = logs || strings.HasPrefix(rest, "[") || strings.HasPrefix(rest, "|") || strings.HasPrefix(rest, "!~") ||
				filter && strings.IndexAny(strings.TrimSpace(equals), "\"'`") == 0
		}
		return sel
	})
	return logs
}

// Metrics returns the metrics query's selectors name, each once.
func Metrics(query string) []string {
	var names []string
	// A query that can't be read to its end still names those before.
	_, _ = scan(query, true, nil, func(name, sel, _ string) string {
		if m, named := metricName(name, sel); named && !slices.Contains(names, m) {
			names = append(names, m)
		}
		return sel
	})
	return names
}

// Follows tells whether query's series last exactly as long as metric's: it only aggregates that metric, and compares,
// filters and joins nothing, any of which can end a series whose metric still has values.
func Follows(query, metric string) bool {
	var text strings.Builder
	n, only := 0, true
	idents, ok := scan(query, true, func(s string) { text.WriteString(s) }, func(name, sel, _ string) string {
		n++
		got, _ := metricName(name, sel)
		only = only && got == metric
		return ""
	})
	return ok && n > 0 && only && !strings.ContainsAny(text.String(), "<>=!") &&
		!slices.ContainsFunc(idents, func(id string) bool { return id != metric && !slices.Contains(plainWords, strings.ToLower(id)) })
}

// metricName is the metric a selector reads, from the name before its braces, a name quoted in them or a __name__
// matcher, whose pattern it is for one that isn't an exact name. named is false when it reads metrics of any name.
func metricName(name, sel string) (metric string, named bool) {
	if name != "" {
		return name, true
	}
	for _, m := range splitMatchers(sel[1 : len(sel)-1]) {
		if isQuotedName(m) {
			return m[1 : len(m)-1], true
		}
		if v, ok := strings.CutPrefix(m, "__name__="); ok {
			v = strings.Trim(strings.TrimPrefix(v, "~"), "\"'`")
			return v, v != "" && v != ".*" && v != ".+"
		}
	}
	return "", false
}

// StreamSelector is the LogQL stream selector for labels, such as {host="web1", container_name="api"}.
func StreamSelector(labels map[string]string) (string, bool) {
	ms, ok := matchers(labels)
	if !ok || len(ms) == 0 {
		return "", false
	}
	return "{" + strings.Join(ms, ", ") + "}", true
}

// filterPromQL keeps only query's series with labels: those matching, on those labels, a series that has exactly
// them, made with label_replace from vector(1).
func filterPromQL(query string, labels map[string]string) string {
	names := sortedKeys(labels)
	series := "vector(1)"
	for _, n := range names {
		series = "label_replace(" + series + ", " + strconv.Quote(n) + ", " + strconv.Quote(labels[n]) + `, "", "")`
	}
	return "(\n" + query + "\n) and on (" + strings.Join(names, ", ") + ") " + series
}

// matchers are the equality matchers for labels, sorted by name. ok is false when a name would need quoting.
func matchers(labels map[string]string) ([]string, bool) {
	var ms []string
	for _, n := range sortedKeys(labels) {
		if !labelName.MatchString(n) {
			return nil, false
		}
		ms = append(ms, n+"="+strconv.Quote(labels[n]))
	}
	return ms, true
}

// withMatchers adds ms to a selector's braces, sel, leaving out those it has already. name is the metric name before
// the braces, if any. A selector that names its metric, before the braces or quoted in them, doesn't get a __name__
// matcher: Prometheus refuses a name set twice, and a mean's label is its family's name, not that of the _sum and
// _count it reads.
func withMatchers(name, sel string, ms []string) string {
	inner := strings.TrimSpace(sel[1 : len(sel)-1])
	inner = strings.TrimSpace(strings.TrimSuffix(inner, ","))
	have := splitMatchers(inner)
	named := name != "" || slices.ContainsFunc(have, isQuotedName)
	var add []string
	if inner != "" {
		add = append(add, inner)
	}
	for _, m := range ms {
		if named && strings.HasPrefix(m, "__name__=") || slices.Contains(have, m) {
			continue
		}
		add = append(add, m)
	}
	return "{" + strings.Join(add, ", ") + "}"
}

// isQuotedName tells whether m, one of splitMatchers's, is a metric name in quotes, as in {"http.requests"}, and not a
// matcher.
func isQuotedName(m string) bool {
	return m != "" && strings.IndexByte("\"'`", m[0]) >= 0 && stringEnd(m, 0) == len(m)
}

// splitMatchers splits a selector's matchers at the commas outside strings, without the spaces around the
// operators, so name = "v" compares equal to name="v".
func splitMatchers(inner string) []string {
	var (
		out []string
		cur strings.Builder
	)
	for i := 0; i < len(inner); i++ {
		switch c := inner[i]; {
		case c == '"' || c == '\'' || c == '`':
			end := stringEnd(inner, i)
			if end < 0 {
				end = len(inner)
			}
			cur.WriteString(inner[i:end])
			i = end - 1
		case c == ',':
			out = append(out, cur.String())
			cur.Reset()
		case c != ' ' && c != '\t' && c != '\n':
			cur.WriteByte(c)
		}
	}
	return append(out, cur.String())
}

// scan walks a query, copying it to emit with each selector's braces replaced by what selector returns, and returns
// the identifiers outside strings and selectors. selector gets the metric name before the braces, if any, the braces,
// and the rest of the query after them. In PromQL, a metric name without braces gets them, empty, so selector sees
// every selector. ok is false for an unterminated string, brace or bracket. emit and selector may be nil, to collect
// identifiers only.
func scan(q string, promql bool, emit func(string), selector func(name, sel, rest string) string) (idents []string, ok bool) {
	if emit == nil {
		emit = func(string) {}
	}
	if selector == nil {
		selector = func(_, s, _ string) string { return s }
	}
	// name is the metric name whose braces come next.
	name := ""
	for i := 0; i < len(q); {
		c := q[i]
		switch {
		case c == '"' || c == '\'' || c == '`':
			end := stringEnd(q, i)
			if end < 0 {
				return nil, false
			}
			emit(q[i:end])
			i = end
		case c == '#':
			end := strings.IndexByte(q[i:], '\n')
			if end < 0 {
				end = len(q) - i
			}
			emit(q[i : i+end])
			i += end
		case c == '[':
			end := strings.IndexByte(q[i:], ']')
			if end < 0 {
				return nil, false
			}
			emit(q[i : i+end+1])
			i += end + 1
		case c == '{':
			end := braceEnd(q, i)
			if end < 0 {
				return nil, false
			}
			emit(selector(name, q[i:end], q[end:]))
			name = ""
			i = end
		case isDigit(c) || c == '.' && i+1 < len(q) && isDigit(q[i+1]):
			j := i + 1
			for j < len(q) && (isIdent(q[j]) || q[j] == '.') {
				j++
			}
			emit(q[i:j])
			i = j
		case isIdentStart(c):
			j := i + 1
			for j < len(q) && isIdent(q[j]) {
				j++
			}
			id := q[i:j]
			idents = append(idents, id)
			emit(id)
			i = j
			if !promql {
				continue
			}
			lower := strings.ToLower(id)
			k := skipSpace(q, i)
			switch {
			case slices.Contains(labelLists, lower):
				if k < len(q) && q[k] == '(' {
					end := strings.IndexByte(q[k:], ')')
					if end < 0 {
						return nil, false
					}
					emit(q[i : k+end+1])
					i = k + end + 1
				}
			case slices.Contains(promKeywords, lower), k < len(q) && q[k] == '(':
				// An aggregation, operator or function.
			case k < len(q) && q[k] == '{':
				name = id
			default:
				emit(selector(id, "{}", q[i:]))
			}
		default:
			emit(q[i : i+1])
			i++
		}
	}
	return idents, true
}

// stringEnd is the index just after the string starting at i, or -1 when it doesn't end.
func stringEnd(q string, i int) int {
	quote := q[i]
	for j := i + 1; j < len(q); j++ {
		switch {
		case q[j] == '\\' && quote != '`':
			j++
		case q[j] == quote:
			return j + 1
		}
	}
	return -1
}

// braceEnd is the index just after the brace that closes the one at i, or -1.
func braceEnd(q string, i int) int {
	for j := i + 1; j < len(q); j++ {
		switch q[j] {
		case '"', '\'', '`':
			end := stringEnd(q, j)
			if end < 0 {
				return -1
			}
			j = end - 1
		case '{':
			return -1
		case '}':
			return j + 1
		}
	}
	return -1
}

func skipSpace(q string, i int) int {
	for i < len(q) && (q[i] == ' ' || q[i] == '\t' || q[i] == '\n' || q[i] == '\r') {
		i++
	}
	return i
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }
func isIdentStart(c byte) bool {
	return c == '_' || c == ':' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}
func isIdent(c byte) bool { return isIdentStart(c) || isDigit(c) }

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
