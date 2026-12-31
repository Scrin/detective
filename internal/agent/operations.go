package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/inventory"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/logmine"
	"github.com/Scrin/detective/internal/promql"
	"github.com/Scrin/detective/internal/query"
)

// A signal over span metrics says how many of a service's requests failed. Which ones is in the span metrics only when
// they keep the span's name, which many leave out for its many values; the traces have it. So a signal that counts
// failed spans brings what they were: the same spans, counted by name in Tempo.

const (
	// maxOperations caps the signals of one candidate whose failed spans are counted, and operationLines the kinds of
	// failure listed for each.
	maxOperations  = 2
	operationLines = 10
	// operationsSpan is the longest time they're counted over, from the signal's start.
	operationsSpan = time.Hour
	// operationsBefore is how long before the signal counting begins, when its query doesn't say what its first value
	// counts over.
	operationsBefore = 5 * time.Minute
	// operationText caps the length of a name or message shown.
	operationText = 200
)

// SpanCounter runs TraceQL metrics queries; query.Traces is the real one.
type SpanCounter interface {
	Metrics(ctx context.Context, q string, start, end time.Time, step time.Duration) ([]query.TraceSeries, error)
}

// statusAttrs are the attributes an HTTP request's status is in, by the current conventions and the ones before.
var statusAttrs = []string{"span.http.response.status_code", "span.http.status_code"}

// failedSpans is the service s is about and the TraceQL condition for the spans it counts as failed. ok is false when
// s doesn't count one service's failed spans, as span metrics have them.
func failedSpans(s detect.Signal) (service, where string, ok bool) {
	for _, ms := range promql.Matchers(s.Query) {
		if !slices.Contains(ms, failedStatus) {
			continue
		}
		var kinds []string
		for _, l := range []string{"service", "service_name"} {
			if v := s.Labels[l]; v != "" && service == "" {
				service = v
			}
		}
		for _, m := range ms {
			switch {
			case m.Op == "=" && service == "" && (m.Label == "service" || m.Label == "service_name"):
				service = m.Value
			case m.Label == "span_kind" && (m.Op == "=" || m.Op == "=~"):
				for k := range strings.SplitSeq(m.Value, "|") {
					kind, known := spanKinds[k]
					if !known {
						return "", "", false
					}
					kinds = append(kinds, "kind = "+kind)
				}
			case m.Label == "span_kind":
				return "", "", false
			}
		}
		if service == "" {
			return "", "", false
		}
		where = fmt.Sprintf("resource.service.name = %q && status = error", service)
		if len(kinds) > 0 {
			where += " && (" + strings.Join(kinds, " || ") + ")"
		}
		return service, where, true
	}
	return "", "", false
}

// failedStatus picks failed spans in span metrics.
var failedStatus = promql.Matcher{Label: "status_code", Op: "=", Value: "STATUS_CODE_ERROR"}

// spanKinds are TraceQL's names for the kinds span metrics have.
var spanKinds = map[string]string{
	"SPAN_KIND_SERVER": "server", "SPAN_KIND_CONSUMER": "consumer", "SPAN_KIND_CLIENT": "client",
	"SPAN_KIND_PRODUCER": "producer", "SPAN_KIND_INTERNAL": "internal",
}

// requestsText says which requests a signal that counts a service's failed ones is about, when each of its query's
// selectors picks those: the ones the service receives, or the ones it makes to others. Without it, triage explained
// failures of the one with the other's errors in the log. A duration doesn't get it: that of a request received holds
// the wait for those made.
func requestsText(q string) string {
	var received, made, failed bool
	for _, ms := range promql.Matchers(q) {
		i := slices.IndexFunc(ms, func(m promql.Matcher) bool { return m.Label == "span_kind" && (m.Op == "=" || m.Op == "=~") })
		if i < 0 {
			return ""
		}
		for k := range strings.SplitSeq(ms[i].Value, "|") {
			switch spanKinds[k] {
			case "server", "consumer":
				received = true
			case "client", "producer":
				made = true
			default:
				return ""
			}
		}
		failed = failed || slices.Contains(ms, failedStatus)
	}
	switch {
	case !failed || received == made:
		return ""
	case received:
		return "it counts only requests the service received (span kinds server and consumer): requests it made to others, and whether those failed, aren't in it\n"
	}
	return "it counts only requests the service made to others (span kinds client and producer): requests it received, and whether those failed, aren't in it\n"
}

// addOperations adds what failed, by name, for a signal that counts a service's failed spans.
func (b *Builder) addOperations(ctx context.Context, p *Pack, s detect.Signal, now time.Time, done *int) {
	if b.Spans == nil || *done >= maxOperations || s.Source != inventory.SourceMetrics || len(s.Series) > 0 {
		return
	}
	service, where, ok := failedSpans(s)
	if !ok {
		return
	}
	*done++
	from, to := s.Start.Add(-operationsBefore), now
	if sh, ok := promql.CountShare(s.Query); ok {
		from = s.Start.Add(-sh.Window)
	}
	if !s.End.IsZero() && s.End.Before(now) {
		to = s.End
	}
	part := ""
	if latest := s.Start.Add(operationsSpan); to.After(latest) {
		to, part = latest, ", the signal's first hour"
	}
	q := "{ " + where + " } | count_over_time() by (name, span:statusMessage, " + strings.Join(statusAttrs, ", ") + ")"
	ss, err := b.Spans.Metrics(ctx, q, from, to, time.Minute)
	kinds, total := operations(ss)
	if err == nil && total == 0 {
		err = errors.New("no such spans in Tempo")
	}
	if err != nil {
		b.missed("operations")
		logging.Or(b.Log).DebugContext(ctx, "evidence missing", "signal", s.ID, "item", "operations", "err", err)
		return
	}
	clock := clockOver(from, to, b.Location)
	var t strings.Builder
	fmt.Fprintf(&t, "%s of %s's failed spans are in the traces Tempo kept from %s to %s%s, by kind:\n", number(total), service, clock(from), clock(to), part)
	for _, k := range kinds[:min(len(kinds), operationLines)] {
		fmt.Fprintf(&t, "  %s × %s", number(k.spans), k.name)
		if k.status != "" {
			t.WriteString(", status " + k.status)
		}
		if k.message != "" {
			t.WriteString(": " + k.message)
		}
		if k.trace != "" {
			t.WriteString("; such as trace " + k.trace)
		}
		t.WriteString("\n")
	}
	if left := len(kinds) - operationLines; left > 0 {
		fmt.Fprintf(&t, "  and %d more kinds\n", left)
	}
	text := strings.TrimRight(t.String(), "\n")
	p.Add(b.Redact, "operations", "what failed: "+s.Summary, text, untrustedRE.MatchString(text))
}

// operation is one kind of failed span: its name, status and message, with what varies in them masked.
type operation struct {
	name, status, message, trace string
	spans                        float64
}

// operations adds the counted spans up by kind, the most frequent first.
func operations(ss []query.TraceSeries) (kinds []operation, total float64) {
	reduce := func(v string) string {
		if v = strings.TrimSpace(v); v == "nil" {
			return ""
		}
		v = logmine.MaskInPaths(v)
		if len(v) > operationText {
			v = strings.ToValidUTF8(v[:operationText], "") + "…"
		}
		return v
	}
	at := map[operation]int{}
	for _, s := range ss {
		n := 0.0
		for _, pt := range s.Points {
			n += pt.V
		}
		if n <= 0 {
			continue
		}
		k := operation{name: reduce(s.Labels["name"]), message: reduce(s.Labels["statusMessage"])}
		for _, a := range statusAttrs {
			if v := s.Labels[a]; k.status == "" && v != "nil" {
				k.status = v
			}
		}
		i, ok := at[k]
		if !ok {
			i = len(kinds)
			at[k] = i
			kinds = append(kinds, k)
		}
		kinds[i].spans += n
		if kinds[i].trace == "" && len(s.TraceIDs) > 0 {
			kinds[i].trace = s.TraceIDs[0]
		}
		total += n
	}
	sort.SliceStable(kinds, func(i, j int) bool {
		if kinds[i].spans != kinds[j].spans {
			return kinds[i].spans > kinds[j].spans
		}
		return kinds[i].name < kinds[j].name
	})
	return kinds, total
}
