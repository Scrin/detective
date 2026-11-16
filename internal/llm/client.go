// Package llm is a small client for one OpenAI-compatible chat completions endpoint: pacing to the
// provider's request limit, and retries on 429 and 5xx. No SDK or framework.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel/trace"

	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/logging"
)

// Message is one chat message. Reasoning and ReasoningContent are only read from responses: servers put a
// model's thinking in one or the other.
type Message struct {
	Role             string     `json:"role"`
	Content          string     `json:"content"`
	ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string     `json:"tool_call_id,omitempty"`
	ReasoningContent string     `json:"reasoning_content,omitempty"`
	Reasoning        string     `json:"reasoning,omitempty"`
}

// ToolCall is a function call the model asks for.
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

// FunctionCall names the function and carries its arguments as a JSON string.
type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Tool is a function the model may call.
type Tool struct {
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}

// ToolFunction describes a callable function with a JSON Schema for its parameters.
type ToolFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters"`
}

// ResponseFormat asks for JSON output.
type ResponseFormat struct {
	Type       string      `json:"type"`
	JSONSchema *JSONSchema `json:"json_schema,omitempty"`
}

// JSONSchema is a named schema for structured output.
type JSONSchema struct {
	Name   string         `json:"name"`
	Schema map[string]any `json:"schema"`
	Strict bool           `json:"strict,omitempty"`
}

// Request is a chat completion request.
type Request struct {
	Model          string          `json:"model"`
	Messages       []Message       `json:"messages"`
	Tools          []Tool          `json:"tools,omitempty"`
	ToolChoice     any             `json:"tool_choice,omitempty"`
	ResponseFormat *ResponseFormat `json:"response_format,omitempty"`
	MaxTokens      int             `json:"max_tokens,omitempty"`
	Temperature    *float64        `json:"temperature,omitempty"`
	// Extra is merged into the body over the endpoint's extra_body, for per-request provider options.
	Extra map[string]any `json:"-"`
	// Purpose says what the request is for, such as triage or classify, for the log. It isn't sent.
	Purpose string `json:"-"`
}

// Response is a chat completion response.
type Response struct {
	ID      string   `json:"id"`
	Model   string   `json:"model"`
	Choices []Choice `json:"choices"`
	Usage   Usage    `json:"usage"`

	// Latency is the time of the successful attempt.
	Latency time.Duration `json:"-"`
	// Attempts counts tries, including retries.
	Attempts int `json:"-"`
	// Header holds the successful response's headers, such as rate-limit headers.
	Header http.Header `json:"-"`
}

// Choice is one completion.
type Choice struct {
	Message      Message `json:"message"`
	FinishReason string  `json:"finish_reason"`
}

// Usage counts tokens.
type Usage struct {
	PromptTokens            int `json:"prompt_tokens"`
	CompletionTokens        int `json:"completion_tokens"`
	TotalTokens             int `json:"total_tokens"`
	CompletionTokensDetails *struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details,omitempty"`
}

// Message returns the first choice's message.
func (r *Response) Message() Message {
	if len(r.Choices) == 0 {
		return Message{}
	}
	return r.Choices[0].Message
}

// Client sends chat completions to the configured endpoint.
type Client struct {
	ep         *conn.Endpoint
	provider   string
	extraBody  map[string]any
	maxRetries int
	clock      clock.Clock
	pacer      *pacer
	// Log, when set, gets each request at DEBUG, retries at INFO or WARN, and the exchanges themselves at TRACE.
	Log *slog.Logger
	// Observe, when set, is told how long each request took, pacing and retries included, in its span's context.
	Observe func(ctx context.Context, purpose string, took time.Duration, err error)
	// Paced, when set, is told how long each attempt waited for requests_per_minute, 0 included.
	Paced func(purpose string, waited time.Duration)
}

// exchangeBytes caps each message in a TRACE exchange, so one request can't flood the log.
const exchangeBytes = 8 << 10

// New returns a client for the endpoint in cfg.
func New(cfg *config.LLM, clk clock.Clock) (*Client, error) {
	ep, err := conn.New(conn.LLM, cfg.BaseURL, cfg.HTTPConfig, time.Duration(cfg.Timeout))
	if err != nil {
		return nil, err
	}
	provider := cfg.ProviderName
	if provider == "" {
		provider = ep.Base.Hostname()
	}
	return &Client{
		ep:         ep,
		provider:   provider,
		extraBody:  cfg.ExtraBody,
		maxRetries: cfg.MaxRetries,
		clock:      clk,
		pacer:      newPacer(clk, cfg.RequestsPerMinute),
	}, nil
}

// Endpoint returns the endpoint the client talks to.
func (c *Client) Endpoint() *conn.Endpoint { return c.ep }

// Chat sends req, waiting for its turn under the request limit and retrying on 429 and 5xx.
func (c *Client) Chat(ctx context.Context, req Request) (*Response, error) {
	return c.chat(ctx, req, true, c.maxRetries)
}

// ChatOnce sends req immediately, once, without pacing or retries. It is for measuring the endpoint itself.
func (c *Client) ChatOnce(ctx context.Context, req Request) (*Response, error) {
	return c.chat(ctx, req, false, 0)
}

func (c *Client) chat(ctx context.Context, req Request, pace bool, maxRetries int) (resp *Response, err error) {
	ctx, span := c.startSpan(ctx, req)
	started := time.Now()
	defer func() {
		endSpan(span, resp, err)
		if c.Observe != nil {
			c.Observe(ctx, req.Purpose, time.Since(started), err)
		}
	}()
	return c.attempts(ctx, span, req, pace, maxRetries)
}

func (c *Client) attempts(ctx context.Context, span trace.Span, req Request, pace bool, maxRetries int) (*Response, error) {
	log := logging.Or(c.Log)
	body, err := c.body(req)
	if err != nil {
		return nil, err
	}
	for attempt := 1; ; attempt++ {
		if pace {
			waited, err := c.pacer.wait(ctx)
			if err != nil {
				return nil, err
			}
			if c.Paced != nil {
				c.Paced(req.Purpose, waited)
			}
			if waited > time.Second {
				paced(span, waited)
				log.DebugContext(ctx, "llm paced", "purpose", req.Purpose, "wait", waited)
			}
		}
		start := c.clock.Now()
		resp, retryAfter, err := c.send(ctx, body)
		if err == nil {
			resp.Latency = c.clock.Now().Sub(start)
			resp.Attempts = attempt
			c.logResponse(ctx, log, req, resp)
			return resp, nil
		}
		if !retryable(err) || attempt > maxRetries {
			log.DebugContext(ctx, "llm request failed", "purpose", req.Purpose, "model", req.Model, "attempts", attempt, "err", err)
			return nil, err
		}
		delay := backoff(attempt)
		if retryAfter > 0 {
			delay = retryAfter
			c.pacer.holdUntil(c.clock.Now().Add(retryAfter))
		}
		// A rate limit is expected on a small quota; anything else is the endpoint failing.
		level := logging.LevelWarn
		if conn.StatusCode(err) == http.StatusTooManyRequests {
			level = logging.LevelInfo
		}
		retried(span, attempt, conn.StatusCode(err), delay, err)
		log.Log(ctx, level, "llm retry", "purpose", req.Purpose, "model", req.Model, "attempt", attempt, "status", conn.StatusCode(err),
			"backoff", delay, "err", err)
		if err := c.clock.Sleep(ctx, delay); err != nil {
			return nil, err
		}
	}
}

// logResponse logs a successful request at DEBUG, and the exchange itself at TRACE.
func (c *Client) logResponse(ctx context.Context, log *slog.Logger, req Request, resp *Response) {
	if !log.Enabled(ctx, logging.LevelDebug) {
		return
	}
	finish := ""
	if len(resp.Choices) > 0 {
		finish = resp.Choices[0].FinishReason
	}
	log.DebugContext(ctx, "llm request", "purpose", req.Purpose, "model", req.Model, "duration", resp.Latency, "attempts", resp.Attempts,
		"prompt_tokens", resp.Usage.PromptTokens, "completion_tokens", resp.Usage.CompletionTokens, "finish_reason", finish,
		"tools", len(req.Tools), "tool_calls", len(resp.Message().ToolCalls), "json_schema", req.ResponseFormat != nil)
	if !log.Enabled(ctx, logging.LevelTrace) {
		return
	}
	messages := make([]map[string]string, 0, len(req.Messages))
	for _, m := range req.Messages {
		messages = append(messages, map[string]string{"role": m.Role, "content": truncate(m.Content, exchangeBytes)})
	}
	answer := resp.Message()
	calls := make([]string, 0, len(answer.ToolCalls))
	for _, t := range answer.ToolCalls {
		calls = append(calls, t.Function.Name+" "+truncate(t.Function.Arguments, exchangeBytes))
	}
	log.Log(ctx, logging.LevelTrace, "llm exchange", "purpose", req.Purpose, "messages", messages,
		"answer", truncate(answer.Content, exchangeBytes), "answer_tool_calls", calls)
}

// truncate cuts s to at most n bytes, on a rune boundary, marking the cut.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}

// body encodes req and merges the endpoint's extra_body and the request's Extra into it.
func (c *Client) body(req Request) ([]byte, error) {
	b, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if len(c.extraBody) == 0 && len(req.Extra) == 0 {
		return b, nil
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	merge(m, c.extraBody)
	merge(m, req.Extra)
	return json.Marshal(m)
}

// merge copies src into dst, merging nested objects key by key.
func merge(dst, src map[string]any) {
	for k, v := range src {
		if sm, ok := v.(map[string]any); ok {
			if dm, ok := dst[k].(map[string]any); ok {
				merge(dm, sm)
				continue
			}
			cp := map[string]any{}
			merge(cp, sm)
			dst[k] = cp
			continue
		}
		dst[k] = v
	}
}

func (c *Client) send(ctx context.Context, body []byte) (*Response, time.Duration, error) {
	resp, err := c.ep.Do(ctx, http.MethodPost, "/chat/completions", nil, bytes.NewReader(body), "application/json")
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	if err := conn.CheckResponse(resp); err != nil {
		return nil, retryAfter(resp.Header, c.clock.Now()), err
	}
	var r Response
	if err := json.NewDecoder(io.LimitReader(resp.Body, conn.MaxResponseBytes)).Decode(&r); err != nil {
		return nil, 0, &conn.DecodeError{URL: resp.Request.URL.Redacted(), ContentType: resp.Header.Get("Content-Type"), Err: err}
	}
	if len(r.Choices) == 0 {
		return nil, 0, errNoChoices
	}
	r.Header = resp.Header
	return &r, 0, nil
}

// errNoChoices is an answer with nothing in it.
var errNoChoices = errors.New("response has no choices")

// What kind of failure an LLM request ended with, from ErrorClass.
const (
	ErrorTimeout     = "timeout"      // the request, or the wait for it, ran out of time
	ErrorCanceled    = "canceled"     // Detective stopped waiting, as when it stops
	ErrorRateLimited = "rate_limited" // the endpoint answered 429
	ErrorServer      = "server"       // the endpoint answered 5xx
	ErrorClient      = "client"       // the endpoint refused the request: a 4xx other than 429
	ErrorResponse    = "response"     // an answer that wasn't one: undecodable, or without choices
	ErrorTransport   = "transport"    // no answer: the connection failed
)

// ErrorClass says whose end a failed request's error is, as one of the Error constants.
func ErrorClass(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return ErrorTimeout
	case errors.Is(err, context.Canceled):
		return ErrorCanceled
	}
	if he, ok := errors.AsType[*conn.HTTPError](err); ok {
		switch {
		case he.StatusCode == http.StatusTooManyRequests:
			return ErrorRateLimited
		case he.StatusCode >= 500:
			return ErrorServer
		default:
			return ErrorClient
		}
	}
	if _, ok := errors.AsType[*conn.DecodeError](err); ok {
		return ErrorResponse
	}
	if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
		return ErrorTimeout
	}
	if errors.Is(err, errNoChoices) {
		return ErrorResponse
	}
	return ErrorTransport
}

// retryable reports whether a failed request is worth repeating: rate limits, server errors and network errors.
func retryable(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if he, ok := errors.AsType[*conn.HTTPError](err); ok {
		return he.StatusCode == http.StatusTooManyRequests || he.StatusCode >= 500
	}
	if _, ok := errors.AsType[*conn.DecodeError](err); ok {
		return false
	}
	return true
}

// backoff is exponential from 2 s, capped at a minute, with jitter.
func backoff(attempt int) time.Duration {
	d := min(2*time.Second<<(attempt-1), time.Minute)
	return d/2 + rand.N(d/2+1) //nolint:gosec // jitter needs no cryptographic randomness
}

// retryAfter reads Retry-After as seconds or an HTTP date, capped at five minutes.
func retryAfter(h http.Header, now time.Time) time.Duration {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return 0
	}
	var d time.Duration
	if s, err := strconv.ParseFloat(v, 64); err == nil {
		d = time.Duration(s * float64(time.Second))
	} else if t, err := http.ParseTime(v); err == nil {
		d = t.Sub(now)
	}
	return min(max(d, 0), 5*time.Minute)
}

// RateLimitHeaders returns the response headers that describe rate limits.
func RateLimitHeaders(h http.Header) map[string]string {
	out := map[string]string{}
	for k, v := range h {
		lk := strings.ToLower(k)
		if strings.Contains(lk, "ratelimit") || strings.Contains(lk, "rate-limit") || lk == "retry-after" {
			out[lk] = strings.Join(v, ", ")
		}
	}
	return out
}

// pacer spaces request starts evenly under a requests-per-minute limit.
type pacer struct {
	mu       sync.Mutex
	clock    clock.Clock
	interval time.Duration
	next     time.Time
}

func newPacer(clk clock.Clock, perMinute float64) *pacer {
	p := &pacer{clock: clk}
	if perMinute > 0 {
		p.interval = time.Duration(float64(time.Minute) / perMinute)
	}
	return p
}

// wait blocks until the next request may start, reserves that slot, and returns how long it waited.
func (p *pacer) wait(ctx context.Context) (time.Duration, error) {
	p.mu.Lock()
	now := p.clock.Now()
	start := now
	if p.next.After(now) {
		start = p.next
	}
	p.next = start.Add(p.interval)
	p.mu.Unlock()
	return start.Sub(now), p.clock.Sleep(ctx, start.Sub(now))
}

// holdUntil delays every later request until t, after the provider asked us to back off.
func (p *pacer) holdUntil(t time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if t.After(p.next) {
		p.next = t
	}
}
