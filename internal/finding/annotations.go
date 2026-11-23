// Package finding publishes candidates and findings: Grafana annotations now; Alertmanager with the LLM triage.
package finding

import (
	"context"
	"html"
	"net/http"
	"strconv"
	"strings"

	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/correlate"
)

// maxTitle caps an annotation's title; Grafana shows it in a tooltip.
const maxTitle = 300

// Annotator shows candidates as Grafana annotations: a point when one opens, a region once it ends.
type Annotator struct {
	ep    *conn.Endpoint
	tags  []string
	webUI string
}

// NewAnnotator writes annotations through ep, which needs a credential that may create them, tagged with tags. webUI
// is where people reach the web UI, such as https://detective.example.com; when it's set, each annotation links to
// its finding or candidate there.
func NewAnnotator(ep *conn.Endpoint, tags []string, webUI string) *Annotator {
	return &Annotator{ep: ep, tags: tags, webUI: strings.TrimSuffix(webUI, "/")}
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

// Tags are the configured tags, plus candidate, the primary entity, severity:critical when that's justified, and
// suppressed with the rule's name when a suppression rule holds the candidate back.
func (a *Annotator) Tags(c correlate.Candidate, f *Finding) []string {
	tags := append([]string{}, a.tags...)
	tags = append(tags, "candidate", "entity:"+c.Primary().Entity.String())
	switch {
	case f != nil:
		tags = append(tags, "severity:"+f.Verdict.Severity, "verdict:"+f.Verdict.Verdict)
	case c.Critical:
		tags = append(tags, "severity:critical")
	}
	if c.Suppressed != nil {
		tags = append(tags, "suppressed", "suppressed:"+c.Suppressed.Rule)
	}
	return tags
}

// Text is the annotation's text: the finding's title, as the web UI lists it, or the candidate's before triage, and a
// link to it in the web UI. Grafana renders the text as sanitised HTML, so the title is escaped: it's shown as text,
// and the only link is the one made here.
func (a *Annotator) Text(c correlate.Candidate, f *Finding) string {
	title, page := c.Title, "/candidates/"+c.Short()
	if f != nil {
		title, page = f.Verdict.Title, "/findings/"+f.Short()
	}
	text := html.EscapeString(truncate(title, maxTitle))
	if a.webUI != "" {
		text += `<br><a href="` + html.EscapeString(a.webUI+page) + `" target="_blank">Open in Detective</a>`
	}
	return text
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
