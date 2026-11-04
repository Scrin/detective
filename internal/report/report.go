// Package report renders the step-by-step reports of the check, probe and discover commands.
package report

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// Status is the outcome of one item.
type Status string

const (
	OK   Status = "ok"
	Warn Status = "warn"
	Fail Status = "FAIL"
	Skip Status = "skip"
	Info Status = "info"
)

// Item is one step or capability.
type Item struct {
	Name   string `json:"name"`
	Status Status `json:"status"`
	Detail string `json:"detail"`
	Hint   string `json:"hint,omitempty"`
}

// Section is everything reported about one connection or model.
type Section struct {
	Name         string `json:"name"`
	URL          string `json:"url,omitempty"`
	Via          string `json:"via,omitempty"`
	Steps        []Item `json:"steps"`
	Capabilities []Item `json:"capabilities,omitempty"`
	// Uncounted leaves the section out of the summary line's count, because it isn't one of the things counted, such
	// as a comparison across sources or the endpoint's rate limit.
	Uncounted bool `json:"-"`
}

// Add appends a step.
func (s *Section) Add(it Item) { s.Steps = append(s.Steps, it) }

// AddCap appends a capability.
func (s *Section) AddCap(it Item) { s.Capabilities = append(s.Capabilities, it) }

// Replace puts it in place of the first step with the same name, or appends it.
func (s *Section) Replace(it Item) {
	for i := range s.Steps {
		if s.Steps[i].Name == it.Name {
			s.Steps[i] = it
			return
		}
	}
	s.Add(it)
}

// Report is a list of sections.
type Report struct {
	Sections []*Section `json:"sections"`
	// Noun names what a section is in the summary line, in the singular, such as "connection".
	Noun string `json:"-"`
}

// Counts returns the number of failed and warning items.
func (r *Report) Counts() (failed, warnings int) {
	for _, s := range r.Sections {
		for _, list := range [][]Item{s.Steps, s.Capabilities} {
			for _, it := range list {
				switch it.Status {
				case Fail:
					failed++
				case Warn:
					warnings++
				}
			}
		}
	}
	return failed, warnings
}

// WriteText renders the report for a terminal.
func (r *Report) WriteText(w io.Writer) error {
	var b strings.Builder
	for i, s := range r.Sections {
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString(s.Name)
		if s.URL != "" {
			fmt.Fprintf(&b, "  %s", s.URL)
		}
		if s.Via != "" {
			fmt.Fprintf(&b, "  (via %s)", s.Via)
		}
		b.WriteString("\n")
		writeItems(&b, s.Steps)
		writeItems(&b, s.Capabilities)
	}
	failed, warnings := r.Counts()
	noun := r.Noun
	if noun == "" {
		noun = "section"
	}
	checked := 0
	for _, s := range r.Sections {
		if !s.Uncounted {
			checked++
		}
	}
	fmt.Fprintf(&b, "\n%s checked: %d failed, %s\n", plural(checked, noun), failed, plural(warnings, "warning"))
	_, err := io.WriteString(w, b.String())
	return err
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

func writeItems(b *strings.Builder, items []Item) {
	for _, it := range items {
		fmt.Fprintf(b, "  %-4s  %-13s %s\n", it.Status, it.Name, it.Detail)
		if it.Hint != "" {
			fmt.Fprintf(b, "  %-4s  %-13s → %s\n", "", "", it.Hint)
		}
	}
}

// WriteJSON renders the report as JSON.
func (r *Report) WriteJSON(w io.Writer) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}
