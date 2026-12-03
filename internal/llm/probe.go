package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/report"
)

// probeMaxTokens leaves room for thinking before the answer.
const probeMaxTokens = 4096

// ProbeResult is what one model supports.
type ProbeResult struct {
	Section *report.Section
	// Features are the settings this model works with.
	Features config.LLMFeatures
	// ThinkingOff is extra_body that turns thinking off, if thinking is on by default and it worked.
	ThinkingOff map[string]any
}

// ProbeRequests is how many requests Probe sends per model, at most.
const ProbeRequests = 8

// Probe tests what the endpoint supports for model: a plain answer, thinking and how to turn it off,
// JSON output, and tool calling. Requests are paced like any other.
func (c *Client) Probe(ctx context.Context, model string) *ProbeResult {
	p := &prober{c: c, model: model, sec: &report.Section{Name: model, URL: c.ep.Base.String()}}
	res := &ProbeResult{Section: p.sec, Features: config.LLMFeatures{Tools: config.ToolsPrompt, ResponseFormat: config.ResponseFormatNone}}

	basic, err := p.chat(ctx, Request{Messages: user("Reply with the single word OK.")})
	if err != nil {
		p.sec.Add(failItem("chat", err))
		return res
	}
	m := basic.Message()
	p.sec.Add(report.Item{
		Name: "chat", Status: report.OK,
		Detail: fmt.Sprintf("answered %q in %s; %s", oneLine(stripThinking(m.Content), 40), basic.Latency.Round(10*time.Millisecond), tokens(basic)),
	})

	p.sec.AddCap(usageItem(basic))
	if !hasThinking(basic) {
		p.sec.Add(report.Item{Name: "thinking", Status: report.Info, Detail: "off, or not visible in responses"})
	} else {
		res.ThinkingOff = p.thinkingToggle(ctx, basic)
		p.reasoningEffort(ctx)
	}

	if p.jsonOutput(ctx, "json_schema", &ResponseFormat{Type: "json_schema", JSONSchema: &JSONSchema{Name: "verdict", Schema: verdictSchema, Strict: true}}) {
		res.Features.ResponseFormat = config.ResponseFormatJSONSchema
	}
	if p.jsonOutput(ctx, "json_object", &ResponseFormat{Type: "json_object"}) && res.Features.ResponseFormat == config.ResponseFormatNone {
		res.Features.ResponseFormat = config.ResponseFormatJSONObject
	}
	if p.tools(ctx) {
		res.Features.Tools = config.ToolsNative
	}

	if h := RateLimitHeaders(p.lastHeader); len(h) > 0 {
		keys := slices.Sorted(maps.Keys(h))
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, k+"="+h[k])
		}
		p.sec.AddCap(report.Item{Name: "rate limit", Status: report.Info, Detail: strings.Join(parts, ", ")})
	} else {
		p.sec.AddCap(report.Item{Name: "rate limit", Status: report.Info, Detail: "no rate-limit headers; `detective probe -burst` measures the limit"})
	}
	if p.retries > 0 {
		p.sec.AddCap(report.Item{Name: "retries", Status: report.Warn, Detail: fmt.Sprintf("%d requests were retried after 429 or 5xx; is requests_per_minute right?", p.retries)})
	}
	return res
}

type prober struct {
	c          *Client
	model      string
	sec        *report.Section
	lastHeader http.Header
	retries    int
}

func (p *prober) chat(ctx context.Context, req Request) (*Response, error) {
	req.Model = p.model
	if req.MaxTokens == 0 {
		req.MaxTokens = probeMaxTokens
	}
	resp, err := p.c.Chat(ctx, req)
	if err != nil {
		return nil, err
	}
	p.lastHeader = resp.Header
	p.retries += resp.Attempts - 1
	return resp, nil
}

// thinkingToggle tries Qwen's chat template switch, which several open-weight model families share.
func (p *prober) thinkingToggle(ctx context.Context, basic *Response) map[string]any {
	off := map[string]any{"chat_template_kwargs": map[string]any{"enable_thinking": false}}
	resp, err := p.chat(ctx, Request{Messages: user("Reply with the single word OK."), Extra: off})
	if err != nil {
		p.sec.Add(report.Item{Name: "thinking", Status: report.Info, Detail: "on by default; " + tokens(basic)})
		p.sec.Add(report.Item{Name: "thinking off", Status: report.Warn, Detail: "chat_template_kwargs.enable_thinking=false failed: " + shortError(err)})
		return nil
	}
	p.sec.Add(report.Item{Name: "thinking", Status: report.Info, Detail: "on by default"})
	if hasThinking(resp) {
		p.sec.Add(report.Item{Name: "thinking off", Status: report.Info, Detail: "chat_template_kwargs.enable_thinking=false doesn't turn it off"})
		return nil
	}
	p.sec.Add(report.Item{
		Name: "thinking off", Status: report.OK,
		Detail: fmt.Sprintf("chat_template_kwargs.enable_thinking=false turns it off: %d → %d completion tokens, %s → %s",
			basic.Usage.CompletionTokens, resp.Usage.CompletionTokens, basic.Latency.Round(10*time.Millisecond), resp.Latency.Round(10*time.Millisecond)),
	})
	return off
}

// reasoningEffort tries OpenAI's reasoning_effort at low and high, which reasoning models from many providers take,
// on a small question the model has to work out, and reports what each took. It suggests neither: a small question
// shows little of what a level changes in a triage, where it can trade the verdicts' quality for cost, which
// `detective eval` measures on real cases.
func (p *prober) reasoningEffort(ctx context.Context) {
	ask := func(effort string) (*Response, error) {
		return p.chat(ctx, Request{Messages: user("Is 391 a prime number? Reply yes or no."), Extra: map[string]any{"reasoning_effort": effort}})
	}
	low, err := ask("low")
	var high *Response
	if err == nil {
		high, err = ask("high")
	}
	if err != nil {
		p.sec.Add(report.Item{Name: "reasoning_effort", Status: report.Info, Detail: "refused: " + shortError(err)})
		return
	}
	p.sec.Add(report.Item{Name: "reasoning_effort", Status: report.Info, Detail: fmt.Sprintf(
		"low and high taken: on a small question, %d and %d completion tokens (%d and %d reasoning), %s and %s; "+
			"a triage shows what it changes, which detective eval compares",
		low.Usage.CompletionTokens, high.Usage.CompletionTokens, low.Usage.ReasoningTokens(), high.Usage.ReasoningTokens(),
		low.Latency.Round(10*time.Millisecond), high.Latency.Round(10*time.Millisecond))})
}

// usageItem says what the endpoint reports of a request's usage, which decides what Detective can count of its cost:
// cached tokens for llm.prices' cached_input, and a cost of its own for a model without a price.
func usageItem(r *Response) report.Item {
	u := r.Usage
	var has, lacks []string
	for _, f := range []struct {
		name string
		ok   bool
	}{
		{"cached tokens", u.PromptTokensDetails != nil},
		{"reasoning tokens", u.CompletionTokensDetails != nil},
		{"a cost", u.Cost != nil},
	} {
		if f.ok {
			has = append(has, f.name)
		} else {
			lacks = append(lacks, f.name)
		}
	}
	detail := "reports " + orNothing(has)
	if len(lacks) > 0 {
		detail += "; not " + strings.Join(lacks, " or ")
	}
	switch {
	case r.CostFrom == CostFromPrices:
		detail += fmt.Sprintf("; at llm.prices, this request cost %.2g %s", r.Cost, r.Currency)
	case u.Cost != nil:
		detail += fmt.Sprintf(" (%g for this request): Detective counts it for a model without a price in llm.prices", *u.Cost)
	default:
		detail += ": give the model a price in llm.prices to count what it costs"
	}
	return report.Item{Name: "usage", Status: report.Info, Detail: detail}
}

func orNothing(s []string) string {
	if len(s) == 0 {
		return "only token counts"
	}
	return strings.Join(s, ", ")
}

var verdictSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"verdict":    map[string]any{"type": "string", "enum": []string{"anomaly", "expected", "inconclusive"}},
		"confidence": map[string]any{"type": "number"},
	},
	"required":             []string{"verdict", "confidence"},
	"additionalProperties": false,
}

const verdictPrompt = `Disk usage on host db1 rose from 40% to 97% in ten minutes while a backup job ran. ` +
	`Is this an anomaly? Answer as a JSON object with "verdict" (one of "anomaly", "expected", "inconclusive") ` +
	`and "confidence" (a number from 0 to 1), and nothing else.`

// jsonOutput checks whether response_format is honoured. It returns true when the answer is the JSON asked for.
func (p *prober) jsonOutput(ctx context.Context, name string, rf *ResponseFormat) bool {
	resp, err := p.chat(ctx, Request{Messages: user(verdictPrompt), ResponseFormat: rf})
	if err != nil {
		if code := conn.StatusCode(err); code == http.StatusBadRequest || code == http.StatusUnprocessableEntity {
			p.sec.AddCap(report.Item{Name: name, Status: report.Info, Detail: "rejected: " + shortError(err)})
		} else {
			p.sec.AddCap(failItem(name, err))
		}
		return false
	}
	if it, ok := cutOff(name, resp); ok {
		p.sec.AddCap(it)
		return false
	}
	content := stripThinking(resp.Message().Content)
	if strings.TrimSpace(content) == "" {
		p.sec.AddCap(report.Item{Name: name, Status: report.Info, Detail: "not enforced: the answer was empty"})
		return false
	}
	var v struct {
		Verdict    string   `json:"verdict"`
		Confidence *float64 `json:"confidence"`
	}
	strict := json.Unmarshal([]byte(content), &v) == nil
	if strict && slices.Contains([]string{"anomaly", "expected", "inconclusive"}, v.Verdict) && v.Confidence != nil {
		p.sec.AddCap(report.Item{Name: name, Status: report.OK, Detail: fmt.Sprintf("honoured: %s", oneLine(content, 80))})
		return true
	}
	if !strict {
		if i, j := strings.Index(content, "{"), strings.LastIndex(content, "}"); i >= 0 && j > i && json.Valid([]byte(content[i:j+1])) {
			p.sec.AddCap(report.Item{Name: name, Status: report.Info, Detail: "not enforced: the answer has JSON inside other text, so the prompt-based protocol is needed"})
			return false
		}
	}
	p.sec.AddCap(report.Item{Name: name, Status: report.Info, Detail: "not enforced: " + oneLine(content, 80)})
	return false
}

var metricsTool = Tool{Type: "function", Function: ToolFunction{
	Name:        "query_metrics",
	Description: "Run a PromQL instant query and return the result.",
	Parameters: map[string]any{
		"type":       "object",
		"properties": map[string]any{"query": map[string]any{"type": "string", "description": "the PromQL expression"}},
		"required":   []string{"query"},
	},
}}

// tools checks native tool calling across a full round trip. It returns true when it works.
func (p *prober) tools(ctx context.Context) bool {
	msgs := user(`How many instances of the api job are up? Find out by calling query_metrics with the query sum(up{job="api"}).`)
	resp, err := p.chat(ctx, Request{Messages: msgs, Tools: []Tool{metricsTool}, ToolChoice: "auto"})
	if err != nil {
		if code := conn.StatusCode(err); code == http.StatusBadRequest || code == http.StatusUnprocessableEntity {
			p.sec.AddCap(report.Item{Name: "tools", Status: report.Info, Detail: "rejected: " + shortError(err)})
		} else {
			p.sec.AddCap(failItem("tools", err))
		}
		return false
	}
	m := resp.Message()
	if it, ok := cutOff("tools", resp); ok {
		p.sec.AddCap(it)
		return false
	}
	if len(m.ToolCalls) == 0 {
		content := stripThinking(m.Content)
		detail := "the model answered without calling the tool"
		if strings.Contains(content, "query_metrics") || strings.Contains(content, "<tool_call>") {
			detail = "the call came back as text, not tool_calls; the server's tool-call parser may be off"
		}
		p.sec.AddCap(report.Item{Name: "tools", Status: report.Info, Detail: detail + ": " + oneLine(content, 80)})
		return false
	}
	call := m.ToolCalls[0]
	var args struct {
		Query string `json:"query"`
	}
	if call.Function.Name != metricsTool.Function.Name || json.Unmarshal([]byte(call.Function.Arguments), &args) != nil || args.Query == "" {
		p.sec.AddCap(report.Item{Name: "tools", Status: report.Warn, Detail: fmt.Sprintf("malformed call: %s(%s)", call.Function.Name, call.Function.Arguments)})
		return false
	}

	msgs = append(msgs,
		Message{Role: "assistant", Content: stripThinking(m.Content), ToolCalls: m.ToolCalls},
		Message{Role: "tool", ToolCallID: call.ID, Content: `{"resultType":"vector","result":[{"metric":{},"value":[1767225600,"3"]}]}`},
	)
	final, err := p.chat(ctx, Request{Messages: msgs, Tools: []Tool{metricsTool}})
	if err != nil {
		p.sec.AddCap(report.Item{Name: "tools", Status: report.Warn, Detail: "the model called the tool, but sending the result back failed: " + shortError(err)})
		return false
	}
	if it, ok := cutOff("tools", final); ok {
		p.sec.AddCap(it)
		return false
	}
	answer := stripThinking(final.Message().Content)
	if !strings.Contains(answer, "3") {
		p.sec.AddCap(report.Item{Name: "tools", Status: report.Warn, Detail: "the model called the tool, but didn't use the result: " + oneLine(answer, 80)})
		return false
	}
	p.sec.AddCap(report.Item{Name: "tools", Status: report.OK, Detail: fmt.Sprintf("native: called query_metrics(%s) and used the result", args.Query)})
	return true
}

// Burst sends up to n minimal requests back to back, without pacing, to find the real rate limit.
func (c *Client) Burst(ctx context.Context, model string, n int) report.Item {
	start := c.clock.Now()
	for i := range n {
		_, err := c.ChatOnce(ctx, Request{Model: model, Messages: user("Hi"), MaxTokens: 1})
		if err == nil {
			continue
		}
		he, ok := errors.AsType[*conn.HTTPError](err)
		if !ok || he.StatusCode != http.StatusTooManyRequests {
			it := failItem("burst", err)
			it.Detail = fmt.Sprintf("request %d failed after %d succeeded in %s: %s", i+1, i, c.clock.Now().Sub(start).Round(time.Second), it.Detail)
			return it
		}
		detail := fmt.Sprintf("429 after %d requests in %s", i, c.clock.Now().Sub(start).Round(time.Second))
		if ra := he.Header.Get("Retry-After"); ra != "" {
			detail += "; Retry-After: " + ra
		}
		return report.Item{Name: "burst", Status: report.OK, Detail: detail, Hint: "set requests_per_minute at or below this"}
	}
	return report.Item{Name: "burst", Status: report.Info, Detail: fmt.Sprintf("no 429 after %d requests in %s", n, c.clock.Now().Sub(start).Round(time.Second))}
}

// cutOff reports a response the token limit stopped. It says nothing about the feature under test: a thinking model
// can spend the whole budget thinking, and how long it thinks varies a lot from run to run.
func cutOff(name string, r *Response) (report.Item, bool) {
	if len(r.Choices) == 0 || r.Choices[0].FinishReason != "length" {
		return report.Item{}, false
	}
	detail := fmt.Sprintf("inconclusive: the answer was cut off at the token limit (%d completion tokens", r.Usage.CompletionTokens)
	if d := r.Usage.CompletionTokensDetails; d != nil && d.ReasoningTokens > 0 {
		detail += fmt.Sprintf(", %d of them thinking", d.ReasoningTokens)
	}
	detail += fmt.Sprintf(", %s)", r.Latency.Round(time.Second))
	return report.Item{Name: name, Status: report.Warn, Detail: detail, Hint: "how long a model thinks varies between runs: probe again, or turn thinking off"}, true
}

func user(content string) []Message { return []Message{{Role: "user", Content: content}} }

func hasThinking(r *Response) bool {
	m := r.Message()
	if m.ReasoningContent != "" || m.Reasoning != "" || strings.Contains(m.Content, "</think>") {
		return true
	}
	return r.Usage.CompletionTokensDetails != nil && r.Usage.CompletionTokensDetails.ReasoningTokens > 0
}

// stripThinking removes a <think>…</think> block that some servers leave in the content.
func stripThinking(s string) string {
	if i := strings.LastIndex(s, "</think>"); i >= 0 {
		s = s[i+len("</think>"):]
	}
	return strings.TrimSpace(s)
}

func tokens(r *Response) string {
	return fmt.Sprintf("%d prompt + %d completion tokens", r.Usage.PromptTokens, r.Usage.CompletionTokens)
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		s = string(r[:n]) + "…"
	}
	return s
}

func failItem(name string, err error) report.Item {
	it := report.Item{Name: name, Status: report.Fail, Detail: shortError(err)}
	if ErrorClass(err) == ErrorQuota {
		it.Detail = "the provider's spending limit or credit is spent: " + it.Detail
		it.Hint = "raise the limit, or add credit, with the provider"
		return it
	}
	switch conn.StatusCode(err) {
	case http.StatusUnauthorized, http.StatusForbidden:
		it.Hint = "check the API key"
	case http.StatusNotFound:
		it.Hint = "check the model name and base_url; `detective check` lists the offered models"
	}
	return it
}

func shortError(err error) string {
	if he, ok := errors.AsType[*conn.HTTPError](err); ok {
		if msg := conn.Message(he.Body); msg != "" {
			return fmt.Sprintf("%d: %s", he.StatusCode, msg)
		}
		return fmt.Sprintf("%d %s", he.StatusCode, http.StatusText(he.StatusCode))
	}
	return err.Error()
}
