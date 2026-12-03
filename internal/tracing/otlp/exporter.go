package otlp

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/Scrin/detective/internal/conn"
)

// Name is the tracing endpoint's name in logs and reports.
const Name = "tracing"

// exporter posts spans as OTLP/protobuf. A TracesData message is the same on the wire as the collector's
// ExportTraceServiceRequest, whose Go package would bring gRPC with it.
type exporter struct {
	ep       *conn.Endpoint
	gzip     bool
	log      *slog.Logger
	exported *prometheus.CounterVec
	stopped  atomic.Bool

	mu     sync.Mutex
	warned time.Time
}

// warnEvery is how often a failing export is logged at WARN; the rest go to DEBUG.
const warnEvery = time.Minute

func newExporter(s *Settings, log *slog.Logger, reg prometheus.Registerer) (*exporter, error) {
	ep, err := Endpoint(s)
	if err != nil {
		return nil, err
	}
	e := &exporter{
		ep: ep, gzip: s.Gzip, log: log,
		exported: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "detective_spans_exported_total", Help: "Spans sent to the tracing endpoint, by result.",
		}, []string{"result"}),
	}
	if reg != nil {
		reg.MustRegister(e.exported)
	}
	for _, result := range []string{"ok", "error"} {
		e.exported.WithLabelValues(result) // at 0 from the start, so the first of either is an increase
	}
	return e, nil
}

// Endpoint is the tracing endpoint for s. Its own requests aren't traced, or each export would make more spans.
func Endpoint(s *Settings) (*conn.Endpoint, error) {
	opts := []conn.Option{conn.WithoutTracing()}
	for k, v := range s.Headers {
		opts = append(opts, conn.WithHeader(k, v))
	}
	return conn.New(Name, s.URL, s.HTTPConfig, s.Timeout, opts...)
}

// Empty is an export with no spans, which `detective check` sends to see that the endpoint takes exports.
func Empty() []byte {
	b, _ := proto.Marshal(&tracepb.TracesData{})
	return b
}

func (e *exporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	if len(spans) == 0 || e.stopped.Load() {
		return nil
	}
	body, err := proto.Marshal(TracesData(spans))
	if err == nil {
		err = e.send(ctx, body)
	}
	result := "ok"
	if err != nil {
		result = "error"
		e.warn(len(spans), err)
	}
	e.exported.WithLabelValues(result).Add(float64(len(spans)))
	return err
}

func (e *exporter) Shutdown(context.Context) error {
	e.stopped.Store(true)
	return nil
}

// warn logs a failed export at WARN, or at DEBUG within a minute of the last warning.
func (e *exporter) warn(spans int, err error) {
	e.mu.Lock()
	now := time.Now()
	level := slog.LevelDebug
	if now.Sub(e.warned) >= warnEvery {
		level, e.warned = slog.LevelWarn, now
	}
	e.mu.Unlock()
	attrs := []any{"endpoint", e.ep.Base.Redacted(), "spans", spans, "err", err}
	if conn.StatusCode(err) == http.StatusRequestEntityTooLarge {
		attrs = append(attrs, "hint", "a proxy in front of the endpoint refused the batch's size: raise its body limit")
	}
	e.log.Log(context.Background(), level, "spans not exported", attrs...)
}

// send posts body, retrying what OTLP says is worth retrying until ctx ends: 429, 502, 503, 504 and network errors.
func (e *exporter) send(ctx context.Context, body []byte) error {
	payload, encoding := body, ""
	if e.gzip {
		var b bytes.Buffer
		zw := gzip.NewWriter(&b)
		_, _ = zw.Write(body)
		if err := zw.Close(); err != nil {
			return err
		}
		payload, encoding = b.Bytes(), "gzip"
	}
	for attempt := 1; ; attempt++ {
		wait, err := e.post(ctx, payload, encoding)
		if err == nil || wait < 0 {
			return err
		}
		if wait == 0 {
			wait = backoff(attempt)
		}
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < wait {
			return err
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return err
		case <-t.C:
		}
	}
}

// post sends one request. It returns how long to wait before trying again: 0 for the usual backoff, and -1 when
// trying again won't help.
func (e *exporter) post(ctx context.Context, payload []byte, encoding string) (time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.ep.URL("", nil).String(), bytes.NewReader(payload))
	if err != nil {
		return -1, err
	}
	req.Header.Set("Content-Type", "application/x-protobuf")
	if encoding != "" {
		req.Header.Set("Content-Encoding", encoding)
	}
	resp, err := e.ep.Client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return -1, err
		}
		return 0, err
	}
	defer resp.Body.Close()
	if err := conn.CheckResponse(resp); err != nil {
		switch resp.StatusCode {
		case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return retryAfter(resp.Header), err
		}
		return -1, err
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if rejected, msg := partialSuccess(b); rejected > 0 {
		return -1, fmt.Errorf("the endpoint rejected %d spans: %s", rejected, msg)
	}
	return -1, nil
}

// backoff is exponential from a second, capped at 30 s, with jitter.
func backoff(attempt int) time.Duration {
	d := min(time.Second<<(attempt-1), 30*time.Second)
	return d/2 + rand.N(d/2+1) //nolint:gosec // jitter needs no cryptographic randomness
}

// retryAfter reads Retry-After as seconds, capped at a minute; 0 when there's none.
func retryAfter(h http.Header) time.Duration {
	s, err := strconv.Atoi(h.Get("Retry-After"))
	if err != nil || s <= 0 {
		return 0
	}
	return min(time.Duration(s)*time.Second, time.Minute)
}

// partialSuccess reads an ExportTraceServiceResponse's partial_success: the spans rejected and why.
func partialSuccess(b []byte) (rejected int64, msg string) {
	inner := field(b, 1, protowire.BytesType)
	if inner == nil {
		return 0, ""
	}
	if v := field(inner, 1, protowire.VarintType); v != nil {
		n, _ := protowire.ConsumeVarint(v)
		rejected = int64(n) //nolint:gosec // a span count
	}
	return rejected, string(field(inner, 2, protowire.BytesType))
}

// field returns the encoded value of the first field num of type typ in b: a varint's bytes, or a bytes field's
// content. It returns nil when there's none or b is malformed.
func field(b []byte, num protowire.Number, typ protowire.Type) []byte {
	for len(b) > 0 {
		n, t, l := protowire.ConsumeTag(b)
		if l < 0 {
			return nil
		}
		b = b[l:]
		vl := protowire.ConsumeFieldValue(n, t, b)
		if vl < 0 {
			return nil
		}
		if n == num && t == typ {
			if t == protowire.BytesType {
				v, _ := protowire.ConsumeBytes(b)
				return v
			}
			return b[:vl]
		}
		b = b[vl:]
	}
	return nil
}

// TracesData converts spans to OTLP, grouped by resource and instrumentation scope.
func TracesData(spans []sdktrace.ReadOnlySpan) *tracepb.TracesData {
	type scopeKey struct{ name, version, schema string }
	type resGroup struct {
		rs     *tracepb.ResourceSpans
		scopes map[scopeKey]*tracepb.ScopeSpans
	}
	var order []*resGroup
	groups := map[attribute.Distinct]*resGroup{}
	for _, s := range spans {
		res := s.Resource()
		key := res.Equivalent()
		g := groups[key]
		if g == nil {
			g = &resGroup{
				rs:     &tracepb.ResourceSpans{Resource: &resourcepb.Resource{Attributes: keyValues(res.Attributes())}, SchemaUrl: res.SchemaURL()},
				scopes: map[scopeKey]*tracepb.ScopeSpans{},
			}
			groups[key] = g
			order = append(order, g)
		}
		is := s.InstrumentationScope()
		sk := scopeKey{is.Name, is.Version, is.SchemaURL}
		ss := g.scopes[sk]
		if ss == nil {
			ss = &tracepb.ScopeSpans{
				Scope:     &commonpb.InstrumentationScope{Name: is.Name, Version: is.Version, Attributes: keyValues(is.Attributes.ToSlice())},
				SchemaUrl: is.SchemaURL,
			}
			g.scopes[sk] = ss
			g.rs.ScopeSpans = append(g.rs.ScopeSpans, ss)
		}
		ss.Spans = append(ss.Spans, span(s))
	}
	td := &tracepb.TracesData{}
	for _, g := range order {
		td.ResourceSpans = append(td.ResourceSpans, g.rs)
	}
	return td
}

func span(s sdktrace.ReadOnlySpan) *tracepb.Span {
	sc := s.SpanContext()
	tid, sid := sc.TraceID(), sc.SpanID()
	out := &tracepb.Span{
		TraceId:                tid[:],
		SpanId:                 sid[:],
		TraceState:             sc.TraceState().String(),
		Flags:                  flags(sc, s.Parent()),
		Name:                   s.Name(),
		Kind:                   kind(s.SpanKind()),
		StartTimeUnixNano:      nanos(s.StartTime()),
		EndTimeUnixNano:        nanos(s.EndTime()),
		Attributes:             keyValues(s.Attributes()),
		DroppedAttributesCount: uint32(max(0, s.DroppedAttributes())), //nolint:gosec // a count
		DroppedEventsCount:     uint32(max(0, s.DroppedEvents())),     //nolint:gosec // a count
		DroppedLinksCount:      uint32(max(0, s.DroppedLinks())),      //nolint:gosec // a count
		Status:                 &tracepb.Status{Code: statusCode(s.Status().Code), Message: s.Status().Description},
	}
	if p := s.Parent(); p.SpanID().IsValid() {
		psid := p.SpanID()
		out.ParentSpanId = psid[:]
	}
	for _, ev := range s.Events() {
		out.Events = append(out.Events, &tracepb.Span_Event{
			TimeUnixNano: nanos(ev.Time), Name: ev.Name, Attributes: keyValues(ev.Attributes),
			DroppedAttributesCount: uint32(max(0, ev.DroppedAttributeCount)), //nolint:gosec // a count
		})
	}
	for _, l := range s.Links() {
		ltid, lsid := l.SpanContext.TraceID(), l.SpanContext.SpanID()
		out.Links = append(out.Links, &tracepb.Span_Link{
			TraceId: ltid[:], SpanId: lsid[:], TraceState: l.SpanContext.TraceState().String(),
			Attributes: keyValues(l.Attributes), Flags: flags(l.SpanContext, trace.SpanContext{}),
			DroppedAttributesCount: uint32(max(0, l.DroppedAttributeCount)), //nolint:gosec // a count
		})
	}
	return out
}

// flags are the W3C trace flags, and whether the parent was remote, as OTLP's span flags carry them.
func flags(sc, parent trace.SpanContext) uint32 {
	f := uint32(sc.TraceFlags()) | uint32(tracepb.SpanFlags_SPAN_FLAGS_CONTEXT_HAS_IS_REMOTE_MASK)
	if parent.IsRemote() {
		f |= uint32(tracepb.SpanFlags_SPAN_FLAGS_CONTEXT_IS_REMOTE_MASK)
	}
	return f
}

func nanos(t time.Time) uint64 {
	if t.IsZero() {
		return 0
	}
	return uint64(t.UnixNano()) //nolint:gosec // times after 1970
}

func kind(k trace.SpanKind) tracepb.Span_SpanKind {
	switch k {
	case trace.SpanKindServer:
		return tracepb.Span_SPAN_KIND_SERVER
	case trace.SpanKindClient:
		return tracepb.Span_SPAN_KIND_CLIENT
	case trace.SpanKindProducer:
		return tracepb.Span_SPAN_KIND_PRODUCER
	case trace.SpanKindConsumer:
		return tracepb.Span_SPAN_KIND_CONSUMER
	}
	return tracepb.Span_SPAN_KIND_INTERNAL
}

// statusCode maps OpenTelemetry's codes, where Error is 1, to OTLP's, where it's 2.
func statusCode(c codes.Code) tracepb.Status_StatusCode {
	switch c {
	case codes.Error:
		return tracepb.Status_STATUS_CODE_ERROR
	case codes.Ok:
		return tracepb.Status_STATUS_CODE_OK
	}
	return tracepb.Status_STATUS_CODE_UNSET
}

func keyValues(kvs []attribute.KeyValue) []*commonpb.KeyValue {
	if len(kvs) == 0 {
		return nil
	}
	out := make([]*commonpb.KeyValue, 0, len(kvs))
	for _, kv := range kvs {
		out = append(out, &commonpb.KeyValue{Key: string(kv.Key), Value: anyValue(kv.Value)})
	}
	return out
}

func anyValue(v attribute.Value) *commonpb.AnyValue {
	switch v.Type() {
	case attribute.BOOL:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: v.AsBool()}}
	case attribute.INT64:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: v.AsInt64()}}
	case attribute.FLOAT64:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: v.AsFloat64()}}
	case attribute.STRING:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v.AsString()}}
	case attribute.BYTESLICE:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_BytesValue{BytesValue: v.AsByteSlice()}}
	case attribute.BOOLSLICE:
		return array(v.AsBoolSlice(), attribute.BoolValue)
	case attribute.INT64SLICE:
		return array(v.AsInt64Slice(), attribute.Int64Value)
	case attribute.FLOAT64SLICE:
		return array(v.AsFloat64Slice(), attribute.Float64Value)
	case attribute.STRINGSLICE:
		return array(v.AsStringSlice(), attribute.StringValue)
	case attribute.SLICE:
		return array(v.AsSlice(), func(x attribute.Value) attribute.Value { return x })
	case attribute.MAP:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_KvlistValue{KvlistValue: &commonpb.KeyValueList{Values: keyValues(v.AsMap())}}}
	case attribute.EMPTY:
		return &commonpb.AnyValue{}
	}
	return &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v.String()}}
}

func array[T any](xs []T, value func(T) attribute.Value) *commonpb.AnyValue {
	vs := make([]*commonpb.AnyValue, len(xs))
	for i, x := range xs {
		vs[i] = anyValue(value(x))
	}
	return &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: vs}}}
}
