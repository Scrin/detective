package agent_test

import (
	"strings"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/agent"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/detect"
	"github.com/Scrin/detective/internal/redact"
)

// TestRejudge checks that a stored case is judged again from its evidence, tool answers included, in one request
// without tools, redacted with today's masks, under the prompt given.
func TestRejudge(t *testing.T) {
	red, err := redact.New([]string{"url"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	f := &fake{replies: []string{`{"verdict": "expected", "severity": "info", "confidence": "high", "title": "Previews failing",
		"summary": "Link previews fail.", "causes": [{"text": "The preview fetch failed.", "evidence": ["E2"], "quotes": ["Error downloading content"]}],
		"next_checks": []}`}}
	tr := agent.NewTriager(f, &config.LLM{Model: "other-model", Features: config.LLMFeatures{ResponseFormat: config.ResponseFormatJSONSchema}}, nil, red, "A chat server.")
	tr.UsePrompt("You judge candidates.", "candidate/1")
	t0 := time.Date(2026, 11, 8, 18, 45, 0, 0, time.UTC)
	c := correlate.Candidate{
		ID: "c@1", Title: "media errors far above their usual rate", Start: t0,
		Signals: []detect.Signal{{ID: "s", Start: t0}},
	}
	stored := &agent.Case{Candidate: c.ID, Model: "first-model", Prompt: "triage/2", Pack: &agent.Pack{Candidate: c.ID, Items: []agent.Evidence{
		{ID: "E1", Kind: "signal", Title: "media errors", Text: "error message far above its usual rate"},
		{ID: "E2", Kind: "tool", Title: `query_logs {"scope": "chat"}`, Text: `msg="Error downloading content" url=https%3A%2F%2Fshop.example.com%2Fitem%2F42`},
	}}}

	cs, err := tr.Rejudge(t.Context(), stored, c, config.SeverityWarning)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.reqs) != 1 || len(f.reqs[0].Tools) != 0 {
		t.Fatalf("%d requests, tools %v: want one, without tools", len(f.reqs), f.reqs[0].Tools)
	}
	msgs := f.reqs[0].Messages
	if len(msgs) != 3 || !strings.HasPrefix(msgs[0].Content, "You judge candidates.") || !strings.Contains(msgs[0].Content, "About this environment:\nA chat server.") ||
		msgs[2].Content != "Give your judgement now." {
		t.Errorf("messages = %+v", msgs)
	}
	if user := msgs[1].Content; !strings.Contains(user, `E2 [tool] query_logs {"scope": "chat"}`) || strings.Contains(user, "shop.example.com") || !strings.Contains(user, "url=url_") {
		t.Errorf("evidence sent:\n%s", user)
	}
	if cs.Prompt != "candidate/1" || cs.Model != "other-model" || cs.Verdict == nil || cs.Verdict.Verdict != "expected" || len(cs.Verdict.Causes) != 1 {
		t.Errorf("case = prompt %q, model %q, verdict %+v", cs.Prompt, cs.Model, cs.Verdict)
	}
}
