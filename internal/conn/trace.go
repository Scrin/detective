package conn

import (
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"

	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/Scrin/detective/internal/tracing"
)

// tracingRoundTripper makes a CLIENT span of each request and sends the trace context with it, so the backend's own
// spans join Detective's trace. The span ends when the response body is closed, so it covers reading the body too.
type tracingRoundTripper struct {
	name string
	next http.RoundTripper
}

func (rt *tracingRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx, span := tracing.Start(req.Context(), req.Method+" "+rt.name, trace.WithSpanKind(trace.SpanKindClient))
	if span.IsRecording() {
		host, port := req.URL.Hostname(), req.URL.Port()
		if port == "" {
			port = map[string]string{"http": "80", "https": "443"}[req.URL.Scheme]
		}
		u := *req.URL
		u.RawQuery, u.User = "", nil
		span.SetAttributes(
			tracing.HTTPMethod.String(req.Method), tracing.URLFull.String(u.String()), tracing.ServerAddress.String(host),
			tracing.Endpoint.String(rt.name),
		)
		if p, err := strconv.Atoi(port); err == nil {
			span.SetAttributes(tracing.ServerPort.Int(p))
		}
	}
	req = req.Clone(ctx)
	tracing.Inject(ctx, propagation.HeaderCarrier(req.Header))
	resp, err := rt.next.RoundTrip(req)
	if err != nil {
		span.SetAttributes(tracing.ErrorType.String(errorType(err)))
		tracing.Fail(span, err)
		span.End()
		return nil, err
	}
	span.SetAttributes(tracing.HTTPStatus.Int(resp.StatusCode))
	if resp.StatusCode >= 400 {
		span.SetAttributes(tracing.ErrorType.String(strconv.Itoa(resp.StatusCode)))
		tracing.Fail(span, &statusError{resp.StatusCode})
	}
	if !span.IsRecording() || resp.Body == nil || resp.Body == http.NoBody {
		span.End()
		return resp, nil
	}
	resp.Body = &spanBody{ReadCloser: resp.Body, span: span}
	return resp, nil
}

// spanBody ends the request's span when the body is closed or read to its end.
type spanBody struct {
	io.ReadCloser
	span trace.Span
	once sync.Once
}

func (b *spanBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		b.end()
	}
	return n, err
}

func (b *spanBody) Close() error {
	b.end()
	return b.ReadCloser.Close()
}

func (b *spanBody) end() { b.once.Do(func() { b.span.End() }) }

type statusError struct{ code int }

func (e *statusError) Error() string { return strconv.Itoa(e.code) + " " + http.StatusText(e.code) }

// errorType names a failed request's error for error.type: a timeout or another connection failure.
func errorType(err error) string {
	if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
		return "timeout"
	}
	return "connection"
}
