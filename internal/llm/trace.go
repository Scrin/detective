package llm

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/tracing"
)

// startSpan starts a request's span, as OpenTelemetry's GenAI conventions describe a chat: what was asked of which
// model, and the messages themselves when they're captured.
func (c *Client) startSpan(ctx context.Context, req Request) (context.Context, trace.Span) {
	ctx, span := tracing.Start(ctx, "chat "+req.Model, trace.WithSpanKind(trace.SpanKindClient))
	if !span.IsRecording() {
		return ctx, span
	}
	span.SetAttributes(
		tracing.GenAIOperation.String("chat"), tracing.GenAIProvider.String(c.provider), tracing.GenAIModel.String(req.Model),
		tracing.Purpose.String(req.Purpose), tracing.ServerAddress.String(c.ep.Base.Hostname()),
	)
	if p, err := strconv.Atoi(c.ep.Base.Port()); err == nil {
		span.SetAttributes(tracing.ServerPort.Int(p))
	}
	if req.MaxTokens > 0 {
		span.SetAttributes(tracing.GenAIMaxTokens.Int(req.MaxTokens))
	}
	if req.Temperature != nil {
		span.SetAttributes(tracing.GenAITemp.Float64(*req.Temperature))
	}
	if req.ResponseFormat != nil {
		span.SetAttributes(tracing.GenAIOutput.String("json"))
	}
	if len(req.Tools) > 0 {
		span.SetAttributes(attribute.Int("detective.llm.tools", len(req.Tools)))
	}
	if tracing.CaptureContent() {
		system, input := genAIInput(req.Messages)
		if system != "" {
			span.SetAttributes(tracing.GenAISystem.String(system))
		}
		span.SetAttributes(tracing.GenAIInput.String(input))
	}
	return ctx, span
}

// endSpan ends a request's span with what came back, or why nothing did.
func endSpan(span trace.Span, resp *Response, err error) {
	defer span.End()
	if !span.IsRecording() {
		return
	}
	if err != nil {
		span.SetAttributes(tracing.ErrorType.String(errorType(err)))
		tracing.Fail(span, err)
		return
	}
	finish := make([]string, 0, len(resp.Choices))
	for _, ch := range resp.Choices {
		finish = append(finish, ch.FinishReason)
	}
	span.SetAttributes(
		tracing.GenAIRespID.String(resp.ID), tracing.GenAIRespModel.String(resp.Model), tracing.GenAIFinish.StringSlice(finish),
		tracing.GenAIInTokens.Int(resp.Usage.PromptTokens), tracing.GenAIOutTokens.Int(resp.Usage.CompletionTokens),
		tracing.HTTPResend.Int(resp.Attempts-1),
	)
	if d := resp.Usage.CompletionTokensDetails; d != nil && d.ReasoningTokens > 0 {
		span.SetAttributes(attribute.Int("gen_ai.usage.reasoning_tokens", d.ReasoningTokens))
	}
	if n := resp.Usage.CachedTokens(); n > 0 {
		span.SetAttributes(attribute.Int("gen_ai.usage.cache_read.input_tokens", n))
	}
	if resp.CostFrom != "" {
		span.SetAttributes(attribute.Float64("detective.llm.cost", resp.Cost), attribute.String("detective.llm.cost_from", resp.CostFrom))
	}
	if tracing.CaptureContent() && len(resp.Choices) > 0 {
		span.SetAttributes(tracing.GenAIOutputMsg.String(genAIOutput(resp.Choices[0])))
	}
}

func errorType(err error) string {
	if code := conn.StatusCode(err); code != 0 {
		return strconv.Itoa(code)
	}
	if _, ok := errors.AsType[*url.Error](err); ok {
		return "connection"
	}
	return "error"
}

// paced and retried are span events: the time a request waited for its turn, and a request tried again.
func paced(span trace.Span, wait time.Duration) {
	span.AddEvent("paced", trace.WithAttributes(attribute.String("detective.llm.wait", wait.String())))
}

func retried(span trace.Span, attempt, status int, delay time.Duration, err error) {
	span.AddEvent("retry", trace.WithAttributes(attribute.Int("detective.llm.attempt", attempt), tracing.HTTPStatus.Int(status),
		attribute.String("detective.llm.backoff", delay.String()), attribute.String("exception.message", err.Error())))
}

// The message shapes of the GenAI conventions: a role and parts, each part text, a tool call or a tool's answer.
type genAIMessage struct {
	Role         string      `json:"role"`
	Parts        []genAIPart `json:"parts"`
	FinishReason string      `json:"finish_reason,omitempty"`
}

type genAIPart struct {
	Type      string          `json:"type"`
	Content   string          `json:"content,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	Response  string          `json:"response,omitempty"`
}

// genAIInput turns messages into the conventions' system instructions and input messages, as JSON.
func genAIInput(ms []Message) (system, input string) {
	var sys []genAIPart
	in := make([]genAIMessage, 0, len(ms))
	for _, m := range ms {
		if m.Role == "system" {
			sys = append(sys, genAIPart{Type: "text", Content: m.Content})
			continue
		}
		in = append(in, genAIMsg(m))
	}
	if len(sys) > 0 {
		b, _ := json.Marshal(sys)
		system = string(b)
	}
	b, _ := json.Marshal(in)
	return system, string(b)
}

func genAIOutput(c Choice) string {
	m := genAIMsg(c.Message)
	m.FinishReason = c.FinishReason
	b, _ := json.Marshal([]genAIMessage{m})
	return string(b)
}

func genAIMsg(m Message) genAIMessage {
	out := genAIMessage{Role: m.Role}
	if m.Role == "tool" {
		out.Parts = append(out.Parts, genAIPart{Type: "tool_call_response", ID: m.ToolCallID, Response: m.Content})
		return out
	}
	if r := m.ReasoningContent + m.Reasoning; r != "" {
		out.Parts = append(out.Parts, genAIPart{Type: "reasoning", Content: r})
	}
	if m.Content != "" {
		out.Parts = append(out.Parts, genAIPart{Type: "text", Content: m.Content})
	}
	for _, t := range m.ToolCalls {
		args := json.RawMessage(t.Function.Arguments)
		if !json.Valid(args) {
			args, _ = json.Marshal(t.Function.Arguments)
		}
		out.Parts = append(out.Parts, genAIPart{Type: "tool_call", ID: t.ID, Name: t.Function.Name, Arguments: args})
	}
	return out
}
