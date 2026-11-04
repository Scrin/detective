package llm_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/llm"
	"github.com/Scrin/detective/internal/report"
)

// fakeLLM is an OpenAI-compatible server. capable models honour tools, response_format and the thinking switch;
// others reject tools, ignore response_format and always think inline.
type fakeLLM struct {
	capable bool
	// fail answers the first fail requests with status failStatus and Retry-After.
	fail       int
	failStatus int
	retryAfter string
	// limit answers 429 after this many requests, when set.
	limit int
	// overthink makes json_schema requests think until max_tokens runs out, leaving no answer.
	overthink bool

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
		http.Error(w, `{"error":{"message":"slow down"}}`, status)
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
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id": "x", "model": body["model"],
		"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": finish}},
		"usage":   map[string]any{"prompt_tokens": 20, "completion_tokens": completion, "total_tokens": 20 + completion},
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
	for range 3 {
		if _, err := c.Chat(context.Background(), llm.Request{Model: "m", Messages: []llm.Message{{Role: "user", Content: "hi"}}}); err != nil {
			t.Fatal(err)
		}
	}
	if got := clk.Now().Sub(time.Unix(0, 0)); got != 12*time.Second {
		t.Errorf("three requests at 10/min took %s, want 12s", got)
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
	}{
		{"429 with Retry-After", &fakeLLM{fail: 2, failStatus: 429, retryAfter: "7"}, "", "", 3, 14 * time.Second},
		{"503 with backoff", &fakeLLM{fail: 1, failStatus: 503}, "", "", 2, time.Second},
		{"400 is final", &fakeLLM{fail: 1, failStatus: 400}, "", "400", 0, 0},
		{"gives up", &fakeLLM{fail: 5, failStatus: 429, retryAfter: "1"}, "  max_retries: 2\n", "429", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clk := clock.NewManual(time.Unix(0, 0))
			c := newClient(t, tc.f, clk, "  requests_per_minute: 0\n"+tc.retries)
			resp, err := c.Chat(context.Background(), llm.Request{Model: "m", Messages: []llm.Message{{Role: "user", Content: "hi"}}})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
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
