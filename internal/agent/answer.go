// Package agent is where the LLM does its work: it classifies log templates and triages candidates. Code builds
// what the model sees, redacts it, and checks what comes back.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/llm"
)

// Chatter sends chat completions; *llm.Client is one.
type Chatter interface {
	Chat(ctx context.Context, req llm.Request) (*llm.Response, error)
}

// Usage is what LLM requests cost: requests and tokens, of which CachedTokens of the prompt came from the provider's
// cache and ReasoningTokens of the completion were the model's reasoning; Cost, in Currency, of all but the Unpriced
// requests, which had no price and reported none, and CostFrom, where it came from (llm.CostFromPrices or
// llm.CostFromProvider). Kept with each case, so a later change of price doesn't rewrite what was spent.
type Usage struct {
	Requests         int
	Retries          int
	PromptTokens     int
	CompletionTokens int
	CachedTokens     int     `json:",omitempty"`
	ReasoningTokens  int     `json:",omitempty"`
	Cost             float64 `json:",omitempty"`
	Currency         string  `json:",omitempty"`
	CostFrom         string  `json:",omitempty"`
	Unpriced         int     `json:",omitempty"`
}

func (u *Usage) add(r *llm.Response) {
	u.Requests++
	u.Retries += max(0, r.Attempts-1)
	u.PromptTokens += r.Usage.PromptTokens
	u.CompletionTokens += r.Usage.CompletionTokens
	u.CachedTokens += r.Usage.CachedTokens()
	u.ReasoningTokens += r.Usage.ReasoningTokens()
	if r.CostFrom == "" {
		u.Unpriced++
		return
	}
	u.Cost += r.Cost
	u.Currency, u.CostFrom = r.Currency, r.CostFrom
}

// Add adds o's requests, tokens and cost to u's.
func (u *Usage) Add(o Usage) {
	u.Requests += o.Requests
	u.Retries += o.Retries
	u.PromptTokens += o.PromptTokens
	u.CompletionTokens += o.CompletionTokens
	u.CachedTokens += o.CachedTokens
	u.ReasoningTokens += o.ReasoningTokens
	u.Cost += o.Cost
	u.Unpriced += o.Unpriced
	if o.CostFrom != "" {
		u.Currency, u.CostFrom = o.Currency, o.CostFrom
	}
}

// ErrCutOff means the answer hit the token limit before it was complete.
var ErrCutOff = errors.New("the answer was cut off at the token limit")

// answer asks for a JSON object matching schema, in whichever way the endpoint supports: a strict JSON schema, JSON
// mode, or an instruction in the prompt. It decodes the answer into out.
func answer(ctx context.Context, c Chatter, features config.LLMFeatures, req llm.Request, name string, schema map[string]any, out any, u *Usage) error {
	switch features.ResponseFormat {
	case config.ResponseFormatJSONSchema:
		req.ResponseFormat = &llm.ResponseFormat{Type: "json_schema", JSONSchema: &llm.JSONSchema{Name: name, Schema: schema, Strict: true}}
	case config.ResponseFormatJSONObject:
		req.ResponseFormat = &llm.ResponseFormat{Type: "json_object"}
	}
	if features.ResponseFormat != config.ResponseFormatJSONSchema {
		b, err := json.Marshal(schema)
		if err != nil {
			return err
		}
		req.Messages = append(req.Messages, llm.Message{Role: "system", Content: "Answer with one JSON object and nothing else. It must match this JSON schema:\n" + string(b)})
	}
	resp, err := c.Chat(ctx, req)
	if err != nil {
		return err
	}
	u.add(resp)
	if resp.Choices[0].FinishReason == "length" {
		return ErrCutOff
	}
	return decodeObject(resp.Message().Content, out)
}

// decodeObject decodes the JSON object in s, tolerating a Markdown fence or words around it.
func decodeObject(s string, out any) error {
	start, end := strings.Index(s, "{"), strings.LastIndex(s, "}")
	if start < 0 || end < start {
		return fmt.Errorf("the answer has no JSON object: %q", trim(s, 200))
	}
	if err := json.Unmarshal([]byte(s[start:end+1]), out); err != nil {
		return fmt.Errorf("the answer isn't the JSON asked for: %w", err)
	}
	return nil
}

func trim(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}
