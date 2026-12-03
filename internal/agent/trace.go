package agent

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/tracing"
)

// StartTriage starts the span a triage of c goes in, as the GenAI conventions describe an agent's work: gathering
// the evidence, the requests to the model and the tools it calls go under it. opts can link it to the evaluation
// that found c.
func (t *Triager) StartTriage(ctx context.Context, c correlate.Candidate, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	ctx, span := tracing.Start(ctx, "invoke_agent triage", opts...)
	if span.IsRecording() {
		span.SetAttributes(tracing.GenAIOperation.String("invoke_agent"), tracing.GenAIAgent.String("triage"),
			tracing.GenAIModel.String(t.model), tracing.Candidate.String(c.ID), tracing.CandidateName.String(c.Title),
			attribute.Int("detective.signals", len(c.Signals)), attribute.String("detective.prompt", t.promptName))
	}
	return ctx, span
}

// EndTriage ends a triage's span with what the triage came to.
func EndTriage(span trace.Span, cs *Case, err error) {
	defer span.End()
	if !span.IsRecording() {
		return
	}
	if cs != nil {
		span.SetAttributes(tracing.GenAIInTokens.Int(cs.Usage.PromptTokens), tracing.GenAIOutTokens.Int(cs.Usage.CompletionTokens),
			attribute.Int("detective.llm.requests", cs.Usage.Requests), attribute.Int("detective.tool_calls", cs.ToolCalls),
			tracing.Problems.Int(len(cs.Problems)))
		if cs.Usage.CostFrom != "" {
			span.SetAttributes(attribute.Float64("detective.llm.cost", cs.Usage.Cost))
		}
		if cs.Pack != nil {
			span.SetAttributes(tracing.Evidence.Int(len(cs.Pack.Items)))
		}
		if v := cs.Verdict; v != nil {
			span.SetAttributes(tracing.Verdict.String(v.Verdict), tracing.Severity.String(v.Severity), tracing.Confidence.String(v.Confidence),
				attribute.String("detective.title", v.Title))
		}
	}
	tracing.Fail(span, err)
}

// toolSpan starts the span of one tool call.
func toolSpan(ctx context.Context, name, id, args string) (context.Context, trace.Span) {
	ctx, span := tracing.Start(ctx, "execute_tool "+name)
	if span.IsRecording() {
		span.SetAttributes(tracing.GenAIOperation.String("execute_tool"), tracing.GenAIToolName.String(name), tracing.GenAIToolType.String("function"),
			tracing.GenAIToolCall.String(id))
		if tracing.CaptureContent() {
			span.SetAttributes(tracing.GenAIToolArgs.String(args))
		}
	}
	return ctx, span
}
