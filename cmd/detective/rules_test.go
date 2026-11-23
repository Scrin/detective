package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/suppress"
)

// TestWriteRules prints the rules with what each held back, each suggestion with its evidence and YAML, and the
// problems one more noise label would suggest a rule for.
func TestWriteRules(t *testing.T) {
	var b bytes.Buffer
	writeRules(&b, suppress.Report{
		Days:  30,
		Rules: []suppress.RuleState{{Name: "dev-box", State: "working", Action: "quiet", Until: "2026-12-23", Candidates: 3, Quieted: 2, Covers: "every signal on host=dev1"}},
		Suggestions: []suppress.Suggestion{{
			Title: "media errors", Action: "skip_triage", Existing: []string{"dev-box"}, Critical: 1,
			Rules: []suppress.SuggestedRule{
				{Name: "template-2150-media", Covers: "log template 2150 on container_name=media"},
				{Name: "template-7-db", Covers: "log template 7 on container_name=db, only alongside another rule's signals", Alongside: true},
			},
			YAML:     "- name: template-2150-media\n  template: 2150\n",
			Findings: []suppress.Evidence{{ShortID: "aaaa1111", Verdict: "expected", Feedback: "noise", Note: "harmless", Title: "media errors", Start: time.Now()}},
		}},
		Almost: []suppress.Almost{{ShortID: "bbbb2222", Title: "disk blip"}},
	})
	out := b.String()
	for _, want := range []string{
		"dev-box  working", "every signal on host=dev1", "Suggested for \"media errors\", skip_triage:\n  template-2150-media: log template 2150 on container_name=media\n  template-7-db: log template 7 on container_name=db, only alongside another rule's signals\n",
		"Their rules are alongside rules: they hold a signal back only next to another rule's, never alone", "With dev-box, configured already.", "Critical candidates among them: 1.",
		"aaaa1111  expected  noise  media errors: harmless", "    - name: template-2150-media\n      template: 2150\n",
		"One more noise label suggests a rule for:\n  bbbb2222  disk blip",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}
