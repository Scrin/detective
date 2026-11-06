// Package finding publishes candidates and findings: Grafana annotations now; Alertmanager with the LLM triage.
package finding

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/correlate"
)

// maxText caps an annotation's text; Grafana shows it in a tooltip.
const maxText = 2000

// Annotator shows candidates as Grafana annotations: a point when one opens, a region once it ends.
type Annotator struct {
	ep   *conn.Endpoint
	tags []string
	loc  *time.Location
}

// NewAnnotator writes annotations through ep, which needs a credential that may create them, tagged with tags.
func NewAnnotator(ep *conn.Endpoint, tags []string, loc *time.Location) *Annotator {
	return &Annotator{ep: ep, tags: tags, loc: loc}
}

type annotation struct {
	Time    int64    `json:"time"`
	TimeEnd int64    `json:"timeEnd,omitempty"`
	Tags    []string `json:"tags"`
	Text    string   `json:"text"`
}

// Create adds an annotation for c, and its finding f when it has one, and returns its ID.
func (a *Annotator) Create(ctx context.Context, c correlate.Candidate, f *Finding) (int64, error) {
	var out struct {
		ID int64 `json:"id"`
	}
	if err := a.ep.DoJSON(ctx, http.MethodPost, "/api/annotations", nil, a.body(c, f), &out); err != nil {
		return 0, err
	}
	return out.ID, nil
}

// Update rewrites the annotation id for c's current state and its finding f, when it has one.
func (a *Annotator) Update(ctx context.Context, id int64, c correlate.Candidate, f *Finding) error {
	return a.ep.DoJSON(ctx, http.MethodPatch, "/api/annotations/"+strconv.FormatInt(id, 10), nil, a.body(c, f), nil)
}

// Delete removes an annotation, such as a candidate's that was folded into another.
func (a *Annotator) Delete(ctx context.Context, id int64) error {
	return a.ep.DoJSON(ctx, http.MethodDelete, "/api/annotations/"+strconv.FormatInt(id, 10), nil, nil, nil)
}

func (a *Annotator) body(c correlate.Candidate, f *Finding) annotation {
	b := annotation{Time: c.Start.UnixMilli(), Tags: a.Tags(c, f), Text: a.Text(c, f)}
	if !c.End.IsZero() {
		b.TimeEnd = c.End.UnixMilli()
	}
	return b
}

// Tags are the configured tags, plus candidate, the primary entity and severity:critical when that's justified.
func (a *Annotator) Tags(c correlate.Candidate, f *Finding) []string {
	tags := append([]string{}, a.tags...)
	tags = append(tags, "candidate", "entity:"+c.Primary().Entity.String())
	switch {
	case f != nil:
		tags = append(tags, "severity:"+f.Verdict.Severity, "verdict:"+f.Verdict.Verdict)
	case c.Critical:
		tags = append(tags, "severity:critical")
	}
	return tags
}

// Text is the annotation's plain text: the title, each signal, the changes before it and whether it recurs.
// Markup characters are removed rather than escaped, so no renderer shows them double-escaped.
func (a *Annotator) Text(c correlate.Candidate, f *Finding) string {
	var b strings.Builder
	if f != nil {
		v := f.Verdict
		fmt.Fprintf(&b, "%s (%s, %s, %s confidence)\n%s", v.Title, v.Verdict, v.Severity, v.Confidence, v.Summary)
		if len(v.Causes) > 0 {
			b.WriteString("\n\nProbable causes:")
			for _, cause := range v.Causes {
				fmt.Fprintf(&b, "\n- %s", cause.Text)
			}
		}
		if len(v.NextChecks) > 0 {
			b.WriteString("\n\nNext checks:")
			for _, n := range v.NextChecks {
				fmt.Fprintf(&b, "\n- %s", n)
			}
		}
		b.WriteString("\n\nDetected: ")
	}
	b.WriteString(c.Title)
	if len(c.Signals) > 1 {
		b.WriteString("\n\nSignals:")
		for _, s := range c.Signals {
			fmt.Fprintf(&b, "\n- %s (%s, from %s)", s.Summary, s.Detector, s.Start.In(a.loc).Format("15:04"))
		}
	}
	if len(c.Changes) > 0 {
		b.WriteString("\n\nChanges before it:")
		for _, ch := range c.Changes {
			fmt.Fprintf(&b, "\n- %s %s", ch.At.In(a.loc).Format("15:04"), ch.Detail)
		}
	}
	if n := len(c.Recurrence); n > 0 {
		fmt.Fprintf(&b, "\n\nSeen at about this time on %d of the last %d days.", n, correlate.RecurrenceDays)
	}
	// The triage's trace goes last, with room kept for it, so cutting the text never loses it.
	trace := ""
	if f != nil && f.TraceID != "" {
		trace = "\n\nTriage trace: " + f.TraceID
	}
	return truncate(stripMarkup(b.String()), maxText-len(trace)) + trace
}

func stripMarkup(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '<' || r == '>' || r == '&' {
			return -1
		}
		return r
	}, s)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut] + "…"
}
