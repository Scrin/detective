package llm_test

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/llm"
	"github.com/Scrin/detective/internal/report"
	"github.com/Scrin/detective/internal/tracing"
	"github.com/Scrin/detective/internal/tracing/tracingtest"
)

// fakeLLM is an OpenAI-compatible server. capable models honour tools, response_format and the thinking switch;
// others reject tools, ignore response_format and always think inline.
type fakeLLM struct {
	capable bool
	// fail answers the first fail requests with status failStatus and Retry-After, and failBody when it's set.
	fail       int
	failStatus int
	retryAfter string
	failBody   string
	// limit answers 429 after this many requests, when set.
	limit int
	// overthink makes json_schema requests think until max_tokens runs out, leaving no answer.
	overthink bool
	// usage, when set, is the usage every answer reports, such as cached tokens or a cost.
	usage map[string]any
	// reasoner always reasons, whatever chat_template_kwargs says, and reports it as reasoning tokens, fewer at
	// reasoning_effort low, as GLM does.
	reasoner bool

	mu     sync.Mutex
	bodies []map[string]any
}

func (f *fakeLLM) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer sk-test" {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	f.bodies = append(f.bodies, body)
	n := len(f.bodies)
	f.mu.Unlock()

	if n <= f.fail || f.limit > 0 && n > f.limit {
		if f.retryAfter != "" {
			w.Header().Set("Retry-After", f.retryAfter)
		}
		status := f.failStatus
		if f.limit > 0 {
			status = http.StatusTooManyRequests
		}
		http.Error(w, cmp.Or(f.failBody, `{"error":{"message":"slow down"}}`), status)
		return
	}
	w.Header().Set("X-Ratelimit-Limit-Requests", "10")
	msg := map[string]any{"role": "assistant"}
	finish := "stop"
	thinkingOff := false
	if k, ok := body["chat_template_kwargs"].(map[string]any); ok && k["enable_thinking"] == false && f.capable {
		thinkingOff = true
	}
	msgs, _ := body["messages"].([]any)
	last, _ := msgs[len(msgs)-1].(map[string]any)
	prompt, _ := last["content"].(string)

	switch {
	case body["tools"] != nil && !f.capable:
		http.Error(w, `{"error":{"message":"tools are not supported"}}`, http.StatusBadRequest)
		return
	case last["role"] == "tool":
		msg["content"] = "3 instances of the api job are up."
	case body["tools"] != nil:
		msg["content"] = ""
		msg["tool_calls"] = []any{map[string]any{"id": "call_1", "type": "function", "function": map[string]any{"name": "query_metrics", "arguments": `{"query":"sum(up{job=\"api\"})"}`}}}
	case body["response_format"] != nil && f.capable:
		msg["content"] = `{"verdict":"expected","confidence":0.7}`
	case strings.Contains(prompt, "JSON"):
		msg["content"] = "Sure! Here it is: {\"verdict\":\"expected\",\"confidence\":0.7}"
	default:
		msg["content"] = "OK"
	}
	completion := 3
	if rf, ok := body["response_format"].(map[string]any); ok && rf["type"] == "json_schema" && f.overthink {
		maxTokens, _ := body["max_tokens"].(float64)
		msg["content"], msg["reasoning_content"], finish, completion = "", "Hmm. ", "length", int(maxTokens)
		thinkingOff = true // the reasoning is already set
	}
	if !thinkingOff {
		completion = 250
		if f.capable {
			msg["reasoning_content"] = "The user wants a short answer."
		} else {
			msg["content"] = "<think>Short answer.</think>" + msg["content"].(string)
		}
	}
	usage := map[string]any{"prompt_tokens": 20, "completion_tokens": completion, "total_tokens": 20 + completion}
	if f.reasoner {
		reasoning := 240
		if body["reasoning_effort"] == "low" {
			reasoning = 50
		}
		msg["reasoning_content"] = "Thinking it over."
		usage = map[string]any{
			"prompt_tokens": 20, "completion_tokens": reasoning + 3, "total_tokens": 23 + reasoning,
			"prompt_tokens_details": map[string]any{"cached_tokens": 0}, "completion_tokens_details": map[string]any{"reasoning_tokens": reasoning},
		}
	}
	if f.usage != nil {
		usage = f.usage
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id": "x", "model": body["model"],
		"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": finish}},
		"usage":   usage,
	})
}

func newClient(t *testing.T, f *fakeLLM, clk clock.Clock, extra string) *llm.Client {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	if err := writeFile(dir+"/key", "sk-test\n"); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse(fmt.Appendf(nil, "llm:\n  base_url: %s/v1\n  api_key_file: key\n  model: m\n%s", srv.URL, extra), dir)
	if err != nil {
		t.Fatal(err)
	}
	c, err := llm.New(cfg.LLM, clk)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func items(s *report.Section) map[string]report.Item {
	m := map[string]report.Item{}
	for _, it := range append(append([]report.Item{}, s.Steps...), s.Capabilities...) {
		m[it.Name] = it
	}
	return m
}

func TestProbeCapable(t *testing.T) {
	c := newClient(t, &fakeLLM{capable: true}, clock.NewManual(time.Unix(0, 0)), "")
	r := c.Probe(context.Background(), "m")
	got := items(r.Section)
	for name, want := range map[string]report.Status{
		"chat": report.OK, "thinking off": report.OK, "json_schema": report.OK, "json_object": report.OK, "tools": report.OK, "rate limit": report.Info,
	} {
		if got[name].Status != want {
			t.Errorf("%s = %s %q, want %s", name, got[name].Status, got[name].Detail, want)
		}
	}
	if r.Features.Tools != config.ToolsNative || r.Features.ResponseFormat != config.ResponseFormatJSONSchema || r.ThinkingOff == nil {
		t.Errorf("features = %+v, thinking off = %v", r.Features, r.ThinkingOff)
	}
	if !strings.Contains(got["thinking off"].Detail, "250 → 3 completion tokens") {
		t.Errorf("thinking off detail = %q", got["thinking off"].Detail)
	}
}

// TestProbeReasoner: of a model that reasons whatever chat_template_kwargs says, the probe reports what
// reasoning_effort low and high took, suggesting neither; and it says what the endpoint reports of a request's usage,
// that without a cost the model needs a price to be counted, and with a price what the request cost.
func TestProbeReasoner(t *testing.T) {
	c := newClient(t, &fakeLLM{capable: true, reasoner: true}, clock.NewManual(time.Unix(0, 0)), "")
	r := c.Probe(context.Background(), "m")
	got := items(r.Section)
	if r.ThinkingOff != nil {
		t.Errorf("thinking off %v: want none, as chat_template_kwargs doesn't turn it off", r.ThinkingOff)
	}
	if it := got["reasoning_effort"]; it.Status != report.Info || !strings.Contains(it.Detail, "low and high taken: on a small question, 53 and 243 completion tokens (50 and 240 reasoning)") {
		t.Errorf("reasoning_effort = %s %q", it.Status, it.Detail)
	}
	if d := got["usage"].Detail; !strings.Contains(d, "reports cached tokens, reasoning tokens; not a cost") || !strings.Contains(d, "give the model a price in llm.prices") {
		t.Errorf("usage = %q", d)
	}

	priced := newClient(t, &fakeLLM{capable: true, reasoner: true}, clock.NewManual(time.Unix(0, 0)), "  currency: EUR\n  prices: { m: { input: 1, output: 2 } }\n")
	if d := items(priced.Probe(context.Background(), "m").Section)["usage"].Detail; !strings.Contains(d, "at llm.prices, this request cost 0.00051 EUR") {
		t.Errorf("usage with a price = %q", d)
	}

	c = newClient(t, &fakeLLM{capable: true, usage: map[string]any{"prompt_tokens": 20, "completion_tokens": 3, "cost": 0.00002}}, clock.NewManual(time.Unix(0, 0)), "")
	if d := items(c.Probe(context.Background(), "m").Section)["usage"].Detail; !strings.Contains(d, "reports a cost; not cached tokens or reasoning tokens (2e-05 for this request)") {
		t.Errorf("usage with a cost = %q", d)
	}
}

func TestProbeOverthinking(t *testing.T) {
	c := newClient(t, &fakeLLM{capable: true, overthink: true}, clock.NewManual(time.Unix(0, 0)), "")
	r := c.Probe(context.Background(), "m")
	got := items(r.Section)["json_schema"]
	if got.Status != report.Warn || !strings.Contains(got.Detail, "inconclusive: the answer was cut off at the token limit (4096 completion tokens") {
		t.Errorf("json_schema = %s %q", got.Status, got.Detail)
	}
	if r.Features.ResponseFormat != config.ResponseFormatJSONObject {
		t.Errorf("response_format = %s, want json_object", r.Features.ResponseFormat)
	}
}

func TestProbeLimited(t *testing.T) {
	c := newClient(t, &fakeLLM{}, clock.NewManual(time.Unix(0, 0)), "")
	r := c.Probe(context.Background(), "m")
	got := items(r.Section)
	if r.Features.Tools != config.ToolsPrompt || r.Features.ResponseFormat != config.ResponseFormatNone || r.ThinkingOff != nil {
		t.Errorf("features = %+v, thinking off = %v", r.Features, r.ThinkingOff)
	}
	if !strings.Contains(got["tools"].Detail, "rejected: 400: tools are not supported") {
		t.Errorf("tools = %q", got["tools"].Detail)
	}
	if !strings.Contains(got["json_schema"].Detail, "JSON inside other text") {
		t.Errorf("json_schema = %q", got["json_schema"].Detail)
	}
	if !strings.Contains(got["thinking off"].Detail, "doesn't turn it off") {
		t.Errorf("thinking off = %q", got["thinking off"].Detail)
	}
	if got["chat"].Detail[:13] != `answered "OK"` {
		t.Errorf("chat = %q, want thinking stripped", got["chat"].Detail)
	}
}

func TestPacing(t *testing.T) {
	clk := clock.NewManual(time.Unix(0, 0))
	c := newClient(t, &fakeLLM{capable: true}, clk, "  requests_per_minute: 10\n")
	var waits []time.Duration
	c.Paced = func(_ string, waited time.Duration) { waits = append(waits, waited) }
	for range 3 {
		if _, err := c.Chat(context.Background(), llm.Request{Model: "m", Messages: []llm.Message{{Role: "user", Content: "hi"}}}); err != nil {
			t.Fatal(err)
		}
	}
	if got := clk.Now().Sub(time.Unix(0, 0)); got != 12*time.Second {
		t.Errorf("three requests at 10/min took %s, want 12s", got)
	}
	if want := []time.Duration{0, 6 * time.Second, 6 * time.Second}; !slices.Equal(waits, want) {
		t.Errorf("waits %v, want %v", waits, want)
	}
}

func TestRetries(t *testing.T) {
	for _, tc := range []struct {
		name      string
		f         *fakeLLM
		retries   string
		wantErr   string
		attempts  int
		minWaited time.Duration
		class     string
	}{
		{"429 with Retry-After", &fakeLLM{fail: 2, failStatus: 429, retryAfter: "7"}, "", "", 3, 14 * time.Second, ""},
		{"503 with backoff", &fakeLLM{fail: 1, failStatus: 503}, "", "", 2, time.Second, ""},
		{"400 is final", &fakeLLM{fail: 1, failStatus: 400}, "", "400", 0, 0, llm.ErrorClient},
		{"gives up", &fakeLLM{fail: 5, failStatus: 429, retryAfter: "1"}, "  max_retries: 2\n", "429", 0, 0, llm.ErrorRateLimited},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := clock.NewManual(time.Unix(0, 0))
			c := newClient(t, tc.f, clk, "  requests_per_minute: 0\n"+tc.retries)
			resp, err := c.Chat(context.Background(), llm.Request{Model: "m", Messages: []llm.Message{{Role: "user", Content: "hi"}}})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				if got := llm.ErrorClass(err); got != tc.class {
					t.Errorf("class %q, want %q", got, tc.class)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if resp.Attempts != tc.attempts {
				t.Errorf("attempts = %d, want %d", resp.Attempts, tc.attempts)
			}
			if waited := clk.Now().Sub(time.Unix(0, 0)); waited < tc.minWaited {
				t.Errorf("waited %s, want at least %s", waited, tc.minWaited)
			}
		})
	}
}

func TestExtraBodyMerge(t *testing.T) {
	f := &fakeLLM{capable: true}
	c := newClient(t, f, clock.NewManual(time.Unix(0, 0)), `  extra_body:
    provider: { zdr: true, data_collection: deny }
    chat_template_kwargs: { foo: bar }
`)
	_, err := c.Chat(context.Background(), llm.Request{
		Model: "m", Messages: []llm.Message{{Role: "user", Content: "hi"}},
		Extra: map[string]any{"chat_template_kwargs": map[string]any{"enable_thinking": false}},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := json.Marshal(f.bodies[0])
	for _, want := range []string{`"provider":{"data_collection":"deny","zdr":true}`, `"chat_template_kwargs":{"enable_thinking":false,"foo":"bar"}`, `"model":"m"`} {
		if !strings.Contains(string(got), want) {
			t.Errorf("body %s lacks %s", got, want)
		}
	}
}

func TestBurst(t *testing.T) {
	c := newClient(t, &fakeLLM{capable: true, limit: 10, retryAfter: "42"}, clock.NewManual(time.Unix(0, 0)), "")
	it := c.Burst(context.Background(), "m", 30)
	if it.Status != report.OK || !strings.Contains(it.Detail, "429 after 10 requests") || !strings.Contains(it.Detail, "Retry-After: 42") {
		t.Errorf("burst = %+v", it)
	}
}

func writeFile(path, content string) error { return os.WriteFile(path, []byte(content), 0o600) }

// TestChatSpan records a request as the GenAI conventions describe a chat: the model, the tokens, a retry as an
// event, each attempt's HTTP request under it, and the messages as sent and received while they're captured.
func TestChatSpan(t *testing.T) {
	rec := tracingtest.Record(t)
	clk := clock.NewManual(time.Unix(0, 0))
	c := newClient(t, &fakeLLM{fail: 1, failStatus: 503, capable: true}, clk, "  requests_per_minute: 0\n  provider_name: example\n")
	var observed []string
	c.Observe = func(ctx context.Context, purpose string, _ time.Duration, err error) {
		observed = append(observed, purpose+" "+tracing.TraceID(ctx))
	}
	req := llm.Request{Model: "m", Purpose: "triage", Messages: []llm.Message{{Role: "system", Content: "You triage."}, {Role: "user", Content: "hi"}}}
	if _, err := c.Chat(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	chats := tracingtest.Named(rec, "chat m")
	if len(chats) != 1 {
		t.Fatalf("spans: %v", rec.Ended())
	}
	s := chats[0]
	for k, want := range map[string]string{
		"gen_ai.operation.name": "chat", "gen_ai.provider.name": "example", "gen_ai.request.model": "m", "gen_ai.response.model": "m",
		"gen_ai.usage.input_tokens": "20", "gen_ai.usage.output_tokens": "250", "detective.llm.purpose": "triage",
		"gen_ai.response.finish_reasons": `["stop"]`, "http.request.resend_count": "1",
		"gen_ai.system_instructions": `[{"type":"text","content":"You triage."}]`,
		"gen_ai.input.messages":      `[{"role":"user","parts":[{"type":"text","content":"hi"}]}]`,
	} {
		if got := tracingtest.Attr(s, k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if out := tracingtest.Attr(s, "gen_ai.output.messages"); !strings.Contains(out, `"type":"reasoning"`) || !strings.Contains(out, `"finish_reason":"stop"`) {
		t.Errorf("gen_ai.output.messages = %s", out)
	}
	if evs := s.Events(); len(evs) != 1 || evs[0].Name != "retry" {
		t.Errorf("events = %v, want the retry", evs)
	}
	if posts := tracingtest.Named(rec, "POST llm"); len(posts) != 2 || posts[0].Parent().SpanID() != s.SpanContext().SpanID() {
		t.Errorf("HTTP spans = %v, want both attempts under the chat", posts)
	}
	if len(observed) != 1 || observed[0] != "triage "+s.SpanContext().TraceID().String() {
		t.Errorf("observed = %v", observed)
	}

	// Without capture, the span has no messages.
	tracing.Configure(true, true, false)
	if _, err := c.Chat(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	last := tracingtest.Named(rec, "chat m")[1]
	if tracingtest.Attr(last, "gen_ai.input.messages") != "" || tracingtest.Attr(last, "gen_ai.output.messages") != "" {
		t.Error("messages captured with capture off")
	}
}

// TestErrorClass names whose end a failure is.
// TestCost: a request to a model with a configured price is costed by it, cached input at the cached price and
// reasoning as output, whatever the provider reports; one without takes the cost its response reports, as
// OpenRouter's do; one with neither has none. Cached input left out is priced as input.
func TestCost(t *testing.T) {
	usage := map[string]any{
		"prompt_tokens": 1000, "completion_tokens": 100, "total_tokens": 1100,
		"prompt_tokens_details": map[string]any{"cached_tokens": 600}, "completion_tokens_details": map[string]any{"reasoning_tokens": 40},
		"cost": 0.5,
	}
	for _, c := range []struct {
		name, extra string
		usage       map[string]any
		cost        float64
		from, cur   string
	}{
		{"priced", "  currency: EUR\n  prices:\n    m: { input: 0.10, cached_input: 0.025, output: 0.40 }\n", usage, 95e-6, llm.CostFromPrices, "EUR"},
		{"cached as input", "  prices:\n    m: { input: 0.10, output: 0.40 }\n", usage, 140e-6, llm.CostFromPrices, ""},
		{"reported", "  currency: credits\n  prices:\n    other: { input: 1, output: 1 }\n", usage, 0.5, llm.CostFromProvider, "credits"},
		{"neither", "", map[string]any{"prompt_tokens": 1000, "completion_tokens": 100}, 0, "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			client := newClient(t, &fakeLLM{capable: true, usage: c.usage}, clock.NewManual(time.Unix(0, 0)), c.extra)
			resp, err := client.Chat(t.Context(), llm.Request{Model: "m", Messages: []llm.Message{{Role: "user", Content: "hi"}}})
			if err != nil {
				t.Fatal(err)
			}
			if math.Abs(resp.Cost-c.cost) > 1e-12 || resp.CostFrom != c.from || resp.Currency != c.cur {
				t.Errorf("cost %g %s from %q, want %g %s from %q", resp.Cost, resp.Currency, resp.CostFrom, c.cost, c.cur, c.from)
			}
			if c.name == "priced" && (resp.Usage.CachedTokens() != 600 || resp.Usage.ReasoningTokens() != 40) {
				t.Errorf("cached %d, reasoning %d: want 600 and 40", resp.Usage.CachedTokens(), resp.Usage.ReasoningTokens())
			}
		})
	}
}

// TestQuota: a spent quota isn't retried, and pauses the client's requests for 15 minutes, failing at once without
// a request; then one tries again. A 402 that says when to try again is waited for and retried, like a rate limit.
func TestQuota(t *testing.T) {
	clk := clock.NewManual(time.Unix(0, 0))
	f := &fakeLLM{capable: true, fail: 1, failStatus: 429, failBody: `{"error":{"message":"ResourceExhausted - token limit exceeded"}}`}
	c := newClient(t, f, clk, "  requests_per_minute: 0\n")
	req := llm.Request{Model: "m", Messages: []llm.Message{{Role: "user", Content: "hi"}}}
	if _, err := c.Chat(context.Background(), req); llm.ErrorClass(err) != llm.ErrorQuota || len(f.bodies) != 1 {
		t.Fatalf("err %v (%s) after %d requests: want quota, unretried", err, llm.ErrorClass(err), len(f.bodies))
	}
	clk.Advance(14 * time.Minute)
	_, err := c.Chat(context.Background(), req)
	if llm.ErrorClass(err) != llm.ErrorQuota || !strings.Contains(err.Error(), "tries the LLM again at 00:15:00 UTC") || len(f.bodies) != 1 {
		t.Fatalf("during the pause: %v after %d requests, want quota at once, without a request", err, len(f.bodies))
	}
	clk.Advance(time.Minute)
	if _, err := c.Chat(context.Background(), req); err != nil || len(f.bodies) != 2 {
		t.Fatalf("after the pause: %v after %d requests, want an answer", err, len(f.bodies))
	}

	f = &fakeLLM{capable: true, fail: 9, failStatus: 402, failBody: `{"error":{"code":402,"message":"Insufficient credits"}}`}
	got := items(newClient(t, f, clock.NewManual(time.Unix(0, 0)), "").Probe(context.Background(), "m").Section)["chat"]
	if !strings.Contains(got.Detail, "the provider's spending limit or credit is spent: ") || got.Hint == "" {
		t.Errorf("the probe on a spent quota: %q, hint %q", got.Detail, got.Hint)
	}

	f = &fakeLLM{capable: true, fail: 1, failStatus: 402, retryAfter: "3"}
	c = newClient(t, f, clock.NewManual(time.Unix(0, 0)), "  requests_per_minute: 0\n")
	if resp, err := c.Chat(context.Background(), req); err != nil || resp.Attempts != 2 {
		t.Errorf("a 402 with Retry-After: %v, want an answer at the second attempt", err)
	}
}

func TestErrorClass(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{fmt.Errorf("chat: %w", context.DeadlineExceeded), llm.ErrorTimeout},
		{context.Canceled, llm.ErrorCanceled},
		{&conn.HTTPError{URL: "https://llm.example.com", StatusCode: http.StatusBadGateway}, llm.ErrorServer},
		{&conn.HTTPError{StatusCode: 429, Body: []byte(`{"error":{"message":"slow down"}}`)}, llm.ErrorRateLimited},
		{&conn.HTTPError{StatusCode: 429, Body: []byte(`{"error":{"code":"ResourceExhausted","message":"ResourceExhausted - token limit exceeded"}}`)}, llm.ErrorQuota},
		{&conn.HTTPError{StatusCode: 429, Body: []byte(`{"error":{"message":"You exceeded your current quota.","code":"insufficient_quota"}}`)}, llm.ErrorQuota},
		{&conn.HTTPError{StatusCode: 402, Body: []byte(`{"error":{"code":402,"message":"Insufficient credits"}}`)}, llm.ErrorQuota},
		{&conn.HTTPError{StatusCode: 402, Header: http.Header{"Retry-After": {"30"}}}, llm.ErrorRateLimited},
		{errors.New("dial tcp 192.0.2.1:443: connect: connection refused"), llm.ErrorTransport},
	} {
		if got := llm.ErrorClass(tc.err); got != tc.want {
			t.Errorf("%v: %q, want %q", tc.err, got, tc.want)
		}
	}
}
