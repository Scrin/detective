package agent

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/logmine"
	"github.com/Scrin/detective/internal/promql"
	"github.com/Scrin/detective/internal/query"
)

// A log signal's examples show what its lines say, but not what happened around them, nor what they have in common.
// The context is the lines just before and after its first line in the same stream: what an error belongs to, such
// as a request, and whether that was then answered. The fields count the values of the fields that vary across its
// lines: when one value makes up most of them, such as one name a resolver failed to look up, that's the thing to
// look at. Lines are read only through the configured scopes, as log analysis is opt-in.

// Limits of the log context and fields.
const (
	// contextAround is how far each side of the first line the context is read, and contextBefore and contextAfter
	// the lines shown each side of it.
	contextAround   = 2 * time.Second
	contextBefore   = 4
	contextAfter    = 6
	contextMaxLines = 200
	contextLineLen  = 300
	// fieldsBefore is how long before the signal its lines are read for the fields, up to fieldsMaxLines.
	fieldsBefore   = 15 * time.Minute
	fieldsMaxLines = 1000
	// fieldsKeys caps the fields shown, fieldsValues the values for each, and fieldsValueLen their length.
	fieldsKeys     = 8
	fieldsValues   = 3
	fieldsValueLen = 80
	// fieldsUnique is the share of distinct values above which a field is mostly unique, such as a trace ID, unless
	// one value still makes up fieldsDominant of the lines.
	fieldsUnique   = 1.0 / 3
	fieldsDominant = 0.3
	// fragmentMin is the shortest text taken from an example to find lines like it.
	fragmentMin = 10
	// maxLogContexts caps the log signals of one candidate that get a context and fields.
	maxLogContexts = 2
)

// addLogContext adds the lines around a log signal's first line, and the values of the fields across its lines.
func (b *Builder) addLogContext(ctx context.Context, p *Pack, s detect.Signal, now time.Time, done *int) {
	if *done >= maxLogContexts || b.Lines == nil || s.Source != inventory.SourceLoki || len(s.Examples) == 0 {
		return
	}
	streams := map[string]string{}
	for k, v := range s.Entity.Labels() {
		if v != "" {
			streams[k] = v
		}
	}
	if len(streams) == 0 {
		return
	}
	// The scope that holds the signal's stream is the one with lines around its first line.
	var sel string
	var around []query.LogLine
	for _, sc := range b.Scopes {
		q, ok := promql.NarrowLogQL(sc.Logs, streams)
		if !ok {
			continue
		}
		lines, _, err := b.Lines.Lines(ctx, q, s.Start.Add(-contextAround), s.Start.Add(contextAround), contextMaxLines)
		if err != nil {
			b.missed("context")
			logging.Or(b.Log).DebugContext(ctx, "evidence missing", "signal", s.ID, "item", "context", "err", err)
			continue
		}
		if len(lines) > 0 {
			sel, around = q, lines
			break
		}
	}
	if sel == "" {
		return
	}
	*done++
	if text := b.contextText(around, s); text != "" && !b.hasText(p, "context", text) {
		p.Add(b.Redact, "context", "the lines around the first one: "+s.Summary, text, true)
	}
	frag := fragment(s.Examples[0])
	if frag == "" {
		return
	}
	from := s.Start.Add(-fieldsBefore)
	lines, truncated, err := b.Lines.Lines(ctx, sel+" |= "+strconv.Quote(frag), from, now, fieldsMaxLines)
	if err != nil {
		b.missed("fields")
		logging.Or(b.Log).DebugContext(ctx, "evidence missing", "signal", s.ID, "item", "fields", "err", err)
		return
	}
	if text := b.fieldsText(lines, truncated, frag, from, now); text != "" && !b.hasText(p, "fields", text) {
		p.Add(b.Redact, "fields", "the fields of lines like: "+s.Summary, text, untrustedRE.MatchString(text))
	}
}

// hasText reports whether the pack already has an item of kind with text, as when a signature and a template
// signal come from the same lines. Items are redacted, so text is redacted the same way to compare.
func (b *Builder) hasText(p *Pack, kind, text string) bool {
	text = b.Redact.String(text)
	return slices.ContainsFunc(p.Items, func(e Evidence) bool { return e.Kind == kind && e.Text == text })
}

// contextText renders the lines around the signal's first line, which is marked.
func (b *Builder) contextText(lines []query.LogLine, s detect.Signal) string {
	example := strings.TrimSpace(s.Examples[0])
	at := slices.IndexFunc(lines, func(l query.LogLine) bool { return strings.TrimSpace(l.Line) == example })
	if at < 0 {
		at = slices.IndexFunc(lines, func(l query.LogLine) bool { return !l.T.Before(s.Start) })
	}
	if at < 0 {
		at = len(lines) - 1
	}
	var out strings.Builder
	out.WriteString("in the same stream, the signal's first line marked >\n")
	for i := max(0, at-contextBefore); i < min(len(lines), at+contextAfter+1); i++ {
		mark := "  "
		if i == at {
			mark = "> "
		}
		fmt.Fprintf(&out, "%s%s %s\n", mark, lines[i].T.In(b.Location).Format("15:04:05.000"), trim(strings.TrimSpace(lines[i].Line), contextLineLen))
	}
	return strings.TrimRight(out.String(), "\n")
}

// fragmentRE is a run of words: letters with spaces, hyphens and apostrophes between them.
var fragmentRE = regexp.MustCompile(`[A-Za-z][A-Za-z ',-]*[A-Za-z]`)

// fragment is the longest run of words in an example's message, to find lines like it: the template's text, as
// variable parts such as numbers, addresses and IDs aren't runs of words. It's empty when there's no run long enough.
func fragment(example string) string {
	best := ""
	for _, m := range fragmentRE.FindAllString(logmine.Prepare(example).Message, -1) {
		if len(m) > len(best) {
			best = m
		}
	}
	if len(best) < fragmentMin {
		return ""
	}
	return best
}

// timeKeys are the fields that hold a line's time.
var timeKeys = []string{"time", "ts", "timestamp", "@timestamp", "t", "date", "datetime"}

// fieldsText counts the values of the fields of structured lines: those that vary, the most concentrated first,
// and those the same in every line. The message, the time and fields that are mostly unique, such as IDs, are left
// out.
func (b *Builder) fieldsText(lines []query.LogLine, truncated bool, frag string, from, to time.Time) string {
	counts := map[string]map[string]int{}
	structured := 0
	for _, l := range lines {
		fs := logmine.Fields(l.Line)
		if fs == nil {
			continue
		}
		structured++
		for k, v := range fs {
			if counts[k] == nil {
				counts[k] = map[string]int{}
			}
			counts[k][v]++
		}
	}
	if structured < 2 {
		return ""
	}
	type field struct {
		key    string
		values []string
		n, top int
	}
	var varying []field
	var same []string
	for k, vs := range counts {
		n := 0
		for _, c := range vs {
			n += c
		}
		if n*2 < structured || slices.Contains([]string{"msg", "message"}, k) || slices.Contains(timeKeys, strings.ToLower(k)) {
			continue // in few lines, the message itself, or the time
		}
		top := 0
		for _, c := range vs {
			top = max(top, c)
		}
		if n >= 6 && float64(len(vs)) > fieldsUnique*float64(n) && float64(top) < fieldsDominant*float64(n) {
			continue // mostly unique, such as a request or trace ID
		}
		values := make([]string, 0, len(vs))
		for v := range vs {
			values = append(values, v)
		}
		sort.Slice(values, func(i, j int) bool {
			if vs[values[i]] != vs[values[j]] {
				return vs[values[i]] > vs[values[j]]
			}
			return values[i] < values[j]
		})
		if len(values) == 1 {
			same = append(same, k+"="+short(b.Redact.Label("", k, values[0])))
			continue
		}
		f := field{key: k, n: n, top: vs[values[0]]}
		for _, v := range values[:min(len(values), fieldsValues)] {
			f.values = append(f.values, fmt.Sprintf("%d× %s", vs[v], short(b.Redact.Label("", k, v))))
		}
		if len(values) > fieldsValues {
			f.values = append(f.values, fmt.Sprintf("and %d more values", len(values)-fieldsValues))
		}
		varying = append(varying, f)
	}
	if len(varying) == 0 && len(same) == 0 {
		return ""
	}
	sort.Slice(varying, func(i, j int) bool {
		si, sj := float64(varying[i].top)/float64(varying[i].n), float64(varying[j].top)/float64(varying[j].n)
		if si != sj {
			return si > sj
		}
		return varying[i].key < varying[j].key
	})
	var out strings.Builder
	fmt.Fprintf(&out, "%d lines containing %q from %s to %s", len(lines), frag, from.In(b.Location).Format("15:04"), to.In(b.Location).Format("15:04"))
	if truncated {
		out.WriteString(" (the first of more)")
	}
	out.WriteString(":\n")
	for _, f := range varying[:min(len(varying), fieldsKeys)] {
		fmt.Fprintf(&out, "  %s: %s\n", f.key, strings.Join(f.values, ", "))
	}
	if len(same) > 0 {
		slices.Sort(same)
		fmt.Fprintf(&out, "  the same in every line: %s\n", strings.Join(same[:min(len(same), fieldsKeys)], ", "))
	}
	return strings.TrimRight(out.String(), "\n")
}

// short quotes a field's value, cut to fieldsValueLen.
func short(v string) string {
	if len(v) > fieldsValueLen {
		v = v[:fieldsValueLen] + "…"
	}
	return strconv.Quote(v)
}
