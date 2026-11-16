package agent

import (
	"context"
	"encoding/json"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/llm"
)

// Rejudge asks for the judgement of a stored case again: the evidence it had, the answers of the tools it called
// among it, under the triager's prompt, model and system card, in one request with no tools. Every model sees the
// same evidence, and none sees an earlier verdict. The evidence is redacted again with the triager's masks, which may
// cover more than they did when it was stored. The answer is checked as a triage's is.
func (t *Triager) Rejudge(ctx context.Context, stored *Case, c correlate.Candidate, maxLLM config.Severity) (*Case, error) {
	p := &Pack{Candidate: c.ID}
	if stored.Pack != nil {
		for _, e := range stored.Pack.Items {
			e.Title, e.Text = t.redact.String(e.Title), t.redact.String(e.Text)
			p.Items = append(p.Items, e)
		}
	}
	cs := &Case{Candidate: c.ID, Model: t.model, Prompt: t.promptName, Pack: p}
	system := t.prompt
	if t.card != "" {
		system += "\nAbout this environment:\n" + t.redact.String(t.card)
	}
	cs.Transcript = []llm.Message{
		{Role: "system", Content: system},
		{Role: "user", Content: "The candidate: " + t.redact.String(c.Title) + "\n\nThe evidence:\n\n" + p.String()},
	}
	req := llm.Request{
		Model: t.model, Extra: t.extra, Purpose: "rejudge",
		Messages: append(cs.Transcript, llm.Message{Role: "user", Content: "Give your judgement now."}),
	}
	var v Verdict
	if err := answer(ctx, t.llm, t.features, req, "verdict", verdictSchema, &v, &cs.Usage); err != nil {
		cs.Error = err.Error()
		return cs, err
	}
	raw, _ := json.Marshal(v)
	req.Messages = append(req.Messages, llm.Message{Role: "assistant", Content: string(raw)})
	cs.Transcript = req.Messages
	if _, err := t.verify(ctx, cs, &v, p, c, maxLLM); err != nil {
		cs.Error = err.Error()
		return cs, err
	}
	return cs, nil
}
