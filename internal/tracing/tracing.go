// Package tracing is how Detective's code records its work as OpenTelemetry spans. Spans start from Tracer, which is
// OpenTelemetry's global tracer provider, so code that traces needs nothing passed to it but a context. Trace
// context goes out with every request (Inject) and comes in with every request the server serves (Extract).
//
// Tracing is off unless the otlp package sets a provider up; off, every span is a no-op that costs next to nothing.
package tracing

import (
	"context"
	"errors"
	"sync/atomic"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/Scrin/detective/internal/version"
)

// Scope is the instrumentation scope Detective's spans carry.
const Scope = "github.com/Scrin/detective"

// EvaluationSpan names the root span of each evaluation, which evaluation_sampling applies to.
const EvaluationSpan = "evaluate"

var (
	// enabled is whether spans are exported; propagate, whether trace context goes out with requests; capture,
	// whether LLM messages go on spans.
	enabled   atomic.Bool
	propagate atomic.Bool
	capture   atomic.Bool
	w3c       = propagation.TraceContext{}
)

// Configure says whether spans are exported, whether trace context goes out with requests and whether LLM messages
// go on spans.
func Configure(on, propagateContext, captureContent bool) {
	enabled.Store(on)
	propagate.Store(on && propagateContext)
	capture.Store(on && captureContent)
}

// Enabled reports whether spans are exported.
func Enabled() bool { return enabled.Load() }

// Tracer returns the tracer Detective's spans start from.
func Tracer() trace.Tracer {
	return otel.Tracer(Scope, trace.WithInstrumentationVersion(version.String()))
}

// Start starts a span, a child of the one in ctx if there is one.
func Start(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	return Tracer().Start(ctx, name, opts...)
}

// Fail marks span as failed with err. A cancelled context isn't a failure: Detective was asked to stop.
func Fail(span trace.Span, err error) {
	if err == nil || errors.Is(err, context.Canceled) {
		return
	}
	span.SetStatus(codes.Error, err.Error())
}

// End ends span, failed when *err isn't nil; for `defer tracing.End(span, &err)`.
func End(span trace.Span, err *error) {
	if err != nil {
		Fail(span, *err)
	}
	span.End()
}

// TraceID returns the ID of the sampled trace ctx is in, or "" when it's in none.
func TraceID(ctx context.Context) string {
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() || !sc.IsSampled() {
		return ""
	}
	return sc.TraceID().String()
}

// LinkTo returns a link to the span in ctx, and false when there's none to link to.
func LinkTo(ctx context.Context) (trace.Link, bool) {
	sc := trace.SpanContextFromContext(ctx)
	return trace.Link{SpanContext: sc}, sc.IsValid()
}

// Inject adds the trace context in ctx to an outgoing request's headers, unless propagation is off or ctx is for a
// bulk read.
func Inject(ctx context.Context, h propagation.TextMapCarrier) {
	if propagate.Load() && ctx.Value(bulkKey{}) == nil {
		w3c.Inject(ctx, h)
	}
}

type bulkKey struct{}

// Bulk returns ctx for bulk reads, such as two weeks of history at start, whose requests don't carry trace context:
// the backends' spans for them would make one trace of tens of megabytes, more than a tracing backend keeps (Tempo's
// default is 5 MB a trace), and it would drop Detective's own spans, which arrive last. The backends' spans stay
// traces of their own, as without propagation.
func Bulk(ctx context.Context) context.Context { return context.WithValue(ctx, bulkKey{}, true) }

// Extract returns ctx with the trace context an incoming request carries, so its span continues the caller's trace.
func Extract(ctx context.Context, h propagation.TextMapCarrier) context.Context {
	return w3c.Extract(ctx, h)
}

// CaptureContent reports whether LLM messages go on spans.
func CaptureContent() bool { return capture.Load() }
