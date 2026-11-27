package agent

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// MetricCatalogue lists the metrics that exist, for list_metrics. query.Metrics is the real one.
type MetricCatalogue interface {
	Names(ctx context.Context, matchers []string, start, end time.Time) ([]string, error)
	SeriesLabels(ctx context.Context, matchers []string, start, end time.Time) ([]map[string]string, bool, error)
}

// Limits of list_metrics.
const (
	// listWindow is how far back a metric's series must reach to be listed.
	listWindow = time.Hour
	// listMaxNames caps the names listed, and listDescribed those described with their labels.
	listMaxNames  = 60
	listDescribed = 12
	// listValues caps the values shown for each label.
	listValues   = 4
	listValueLen = 40
)

// catalogue returns what lists metrics: Catalogue, or the metrics source when it can.
func (t *Tools) catalogue() MetricCatalogue {
	if t.Catalogue != nil {
		return t.Catalogue
	}
	c, _ := t.Sources.Metrics.(MetricCatalogue)
	return c
}

// listMetrics lists the metrics with series in the last hour whose names contain word, any case, and whose series
// match labels, a list of label matchers. The first few are described with their labels and some of their values.
func (t *Tools) listMetrics(ctx context.Context, word, labels string) (string, error) {
	cat := t.catalogue()
	if cat == nil {
		return "", errors.New("this metrics source can't list metrics")
	}
	word = strings.TrimSpace(word)
	labels = strings.TrimSpace(labels)
	labels = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(labels, "{"), "}"))
	if word == "" && labels == "" {
		return "", errors.New("give a word in the metric's name, label matchers such as host=\"web1\", or both")
	}
	var parts []string
	if word != "" {
		parts = append(parts, "__name__=~"+strconv.Quote("(?i).*"+regexp.QuoteMeta(word)+".*"))
	}
	if labels != "" {
		parts = append(parts, labels)
	}
	selector := "{" + strings.Join(parts, ", ") + "}"
	end := t.Now()
	start := end.Add(-listWindow)
	names, err := cat.Names(ctx, []string{selector}, start, end)
	if err != nil {
		return "", err
	}
	if len(names) == 0 {
		return fmt.Sprintf("no metric has series matching %s in the last hour; try another word or fewer labels", selector), nil
	}
	names = byRelevance(names, word)
	var b strings.Builder
	fmt.Fprintf(&b, "%d metrics have series matching %s in the last hour", len(names), selector)
	if len(names) > listDescribed {
		fmt.Fprintf(&b, "; the %d closest to the word with their labels", listDescribed)
	}
	b.WriteString(":\n")

	described := names[:min(len(names), listDescribed)]
	matchers := make([]string, len(described))
	for i, n := range described {
		matchers[i] = "{__name__=" + strconv.Quote(n) + labelSuffix(labels) + "}"
	}
	series, more, err := cat.SeriesLabels(ctx, matchers, start, end)
	if err != nil {
		return "", err
	}
	byName := map[string][]map[string]string{}
	for _, s := range series {
		byName[s["__name__"]] = append(byName[s["__name__"]], s)
	}
	for _, n := range described {
		ss := byName[n]
		if len(ss) == 0 && !more {
			// The name is in the index for the hour, but no series has samples in it: it stopped reporting.
			fmt.Fprintf(&b, "%s: no series in the last hour\n", n)
			continue
		}
		count := strconv.Itoa(len(ss))
		if more {
			count = "at least " + count
		}
		fmt.Fprintf(&b, "%s: %s series", n, count)
		if desc := describeLabels(ss, t.Redact.Label); desc != "" {
			b.WriteString("; labels: " + desc)
		}
		b.WriteString("\n")
	}
	if rest := names[len(described):]; len(rest) > 0 {
		shown := rest[:min(len(rest), listMaxNames-len(described))]
		fmt.Fprintf(&b, "Also: %s", strings.Join(shown, ", "))
		if left := len(rest) - len(shown); left > 0 {
			fmt.Fprintf(&b, ", and %d more", left)
		}
		b.WriteString(". Ask with a narrower word or more labels to see their labels.\n")
	}
	return b.String(), nil
}

// byRelevance orders names by how closely they match word, in any case: the name itself first, then names starting
// with it, then the rest, each alphabetically.
func byRelevance(names []string, word string) []string {
	w := strings.ToLower(word)
	rank := func(n string) int {
		switch l := strings.ToLower(n); {
		case w == "":
			return 0
		case l == w:
			return 0
		case strings.HasPrefix(l, w):
			return 1
		}
		return 2
	}
	out := slices.Clone(names)
	slices.SortStableFunc(out, func(a, b string) int { return rank(a) - rank(b) })
	return out
}

// labelSuffix is labels as more matchers after a metric name's, or nothing.
func labelSuffix(labels string) string {
	if labels == "" {
		return ""
	}
	return ", " + labels
}

// describeLabels names each label of series, but the metric name, with how many values it has and a few of them, each
// as mask writes it in its series' job.
func describeLabels(series []map[string]string, mask func(job, label, value string) string) string {
	values := map[string][]string{}
	for _, s := range series {
		for k, v := range s {
			if v = mask(s["job"], k, v); k != "__name__" && !slices.Contains(values[k], v) {
				values[k] = append(values[k], v)
			}
		}
	}
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		vs := values[k]
		slices.Sort(vs)
		shown := make([]string, 0, listValues)
		for _, v := range vs[:min(len(vs), listValues)] {
			if len(v) > listValueLen {
				v = v[:listValueLen] + "…"
			}
			shown = append(shown, v)
		}
		list := strings.Join(shown, ", ")
		if len(vs) > listValues {
			list += ", …"
		}
		parts = append(parts, fmt.Sprintf("%s (%d: %s)", k, len(vs), list))
	}
	return strings.Join(parts, ", ")
}
