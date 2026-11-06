// Package otlp sets Detective's tracing up: the OpenTelemetry SDK's provider, its sampler, and an exporter that sends
// spans as OTLP/protobuf over HTTP through internal/conn, so the endpoint takes Prometheus's http_config like every
// other connection. It uses OTLP's message types without OpenTelemetry's exporters, which would bring gRPC.
package otlp

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/tracing"
	"github.com/Scrin/detective/internal/version"
)

// Provider is the running tracing: the SDK's provider and its exporter. A nil Provider is off.
type Provider struct {
	tp       *sdktrace.TracerProvider
	settings *Settings
}

// Options are what Setup needs besides the settings.
type Options struct {
	// Registerer gets the exporter's metrics; nil registers none.
	Registerer prometheus.Registerer
	// Log gets export failures, at most one a minute, at WARN.
	Log *slog.Logger
	// Command names the command in the resource, for every command but run.
	Command string
}

// Setup starts tracing with s, or leaves it off when s is nil, and makes it global. Shut the provider down to send
// what's still queued.
func Setup(ctx context.Context, s *Settings, o Options) (*Provider, error) {
	log := logging.Or(o.Log)
	if s == nil {
		tracing.Configure(false, false, false)
		otel.SetTracerProvider(noop.NewTracerProvider())
		return nil, nil
	}
	exp, err := newExporter(s, log, o.Registerer)
	if err != nil {
		return nil, err
	}
	res, err := newResource(ctx, s, o.Command)
	if err != nil {
		return nil, err
	}
	ended := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "detective_spans_total",
		Help: "Spans Detective recorded for export. What detective_spans_exported_total lacks of it, the queue dropped.",
	})
	if o.Registerer != nil {
		o.Registerer.MustRegister(ended)
	}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithResource(res),
		sdktrace.WithSampler(newSampler(s.Sampling, s.EvaluationSampling)),
		sdktrace.WithRawSpanLimits(spanLimits()),
		sdktrace.WithSpanProcessor(counter{ended}),
		sdktrace.WithBatcher(exp, sdktrace.WithMaxQueueSize(maxQueue), sdktrace.WithBatchTimeout(batchTimeout),
			sdktrace.WithExportTimeout(s.Timeout*3)),
	)
	// Export failures are logged by the exporter; the SDK's own reports of them would repeat it.
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) { log.Debug("tracing", "err", err) }))
	otel.SetTracerProvider(tp)
	tracing.Configure(true, s.Propagate, s.CaptureLLMContent)
	return &Provider{tp: tp, settings: s}, nil
}

const (
	// maxQueue is how many spans wait for export before new ones are dropped: a few minutes of a busy evaluation.
	maxQueue     = 16384
	batchTimeout = 5 * time.Second
)

// spanLimits keeps the SDK's caps on events and links, but not its cap on an attribute's length, which would cut an
// LLM span's messages short: the backend decides what it keeps.
func spanLimits() sdktrace.SpanLimits {
	l := sdktrace.NewSpanLimits()
	l.AttributeValueLengthLimit = -1
	l.AttributeCountLimit = 256
	return l
}

// Settings returns what the provider was started with, or nil when it's off.
func (p *Provider) Settings() *Settings {
	if p == nil {
		return nil
	}
	return p.settings
}

// Shutdown sends the spans still queued and stops. It's safe on a nil provider.
func (p *Provider) Shutdown(ctx context.Context) error {
	if p == nil {
		return nil
	}
	return p.tp.Shutdown(ctx)
}

// ForceFlush sends the spans queued so far. It's safe on a nil provider.
func (p *Provider) ForceFlush(ctx context.Context) error {
	if p == nil {
		return nil
	}
	return p.tp.ForceFlush(ctx)
}

// counter counts the spans that end sampled, so the queue's drops show against what was exported.
type counter struct{ ended prometheus.Counter }

func (c counter) OnStart(context.Context, sdktrace.ReadWriteSpan) {}
func (c counter) OnEnd(s sdktrace.ReadOnlySpan) {
	if s.SpanContext().IsSampled() {
		c.ended.Inc()
	}
}
func (c counter) Shutdown(context.Context) error   { return nil }
func (c counter) ForceFlush(context.Context) error { return nil }

// newResource describes this Detective: its name, version and instance, with the configured attributes over them.
func newResource(ctx context.Context, s *Settings, command string) (*resource.Resource, error) {
	attrs := []attribute.KeyValue{
		attribute.String("service.name", "detective"),
		attribute.String("service.version", version.String()),
		attribute.String("service.instance.id", instanceID()),
	}
	if command != "" && command != "run" {
		attrs = append(attrs, attribute.String("detective.command", command))
	}
	for k, v := range s.Resource {
		attrs = append(attrs, attribute.String(k, v))
	}
	res, err := resource.New(ctx, resource.WithTelemetrySDK(), resource.WithAttributes(attrs...))
	if err != nil && !errors.Is(err, resource.ErrPartialResource) {
		return nil, fmt.Errorf("tracing resource: %w", err)
	}
	return res, nil
}

// instanceID is a random UUID for this process, as service.instance.id asks.
func instanceID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// sampler follows a caller's decision and samples the traces Detective starts itself by trace ID: evaluations at
// their own rate, everything else at the general one.
type sampler struct {
	all, evaluation sdktrace.Sampler
}

func newSampler(all, evaluation float64) sdktrace.Sampler {
	return sdktrace.ParentBased(sampler{all: sdktrace.TraceIDRatioBased(all), evaluation: sdktrace.TraceIDRatioBased(evaluation)})
}

func (s sampler) ShouldSample(p sdktrace.SamplingParameters) sdktrace.SamplingResult {
	if p.Name == tracing.EvaluationSpan {
		return s.evaluation.ShouldSample(p)
	}
	return s.all.ShouldSample(p)
}

func (s sampler) Description() string {
	return fmt.Sprintf("Detective{%s, evaluations %s}", s.all.Description(), s.evaluation.Description())
}
