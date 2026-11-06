// Package conn is the shared connection layer: every backend is an Endpoint built from a base URL
// and a Prometheus http_config block, reached directly or through Grafana's datasource proxy.
package conn

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"time"

	pconfig "github.com/prometheus/common/config"

	"github.com/Scrin/detective/internal/version"
)

// MaxResponseBytes caps how much of a response body is read.
const MaxResponseBytes = 64 << 20

// Endpoint is one HTTP API: a base URL, which may carry a path prefix, and a client with its auth and TLS.
type Endpoint struct {
	// Name identifies the endpoint in logs and reports, such as "loki" or "alertmanager[1]".
	Name string
	// Base is the API base URL. Request paths are joined onto its path.
	Base *url.URL
	// Client carries authentication, TLS and the timeout.
	Client *http.Client
	// HTTPConfig is what Client was built from, kept for diagnostics.
	HTTPConfig pconfig.HTTPClientConfig
	// Via names the proxy the endpoint is reached through, if any.
	Via string
}

// Option adjusts an Endpoint's client.
type Option func(*options)

type options struct {
	header   http.Header
	untraced bool
}

// WithoutTracing leaves the endpoint's requests out of traces, for the endpoint traces are sent to.
func WithoutTracing() Option {
	return func(o *options) { o.untraced = true }
}

// WithHeader adds a header to every request, such as X-Grafana-Org-Id.
func WithHeader(key, value string) Option {
	return func(o *options) {
		if o.header == nil {
			o.header = http.Header{}
		}
		o.header.Set(key, value)
	}
}

// New builds an Endpoint for rawURL with the given http_config.
func New(name, rawURL string, cfg pconfig.HTTPClientConfig, timeout time.Duration, opts ...Option) (*Endpoint, error) {
	base, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	rt, err := pconfig.NewRoundTripperFromConfig(cfg, name, pconfig.WithUserAgent(version.UserAgent()))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if len(o.header) > 0 {
		rt = &headerRoundTripper{header: o.header, next: rt}
	}
	if !o.untraced {
		rt = &tracingRoundTripper{name: name, next: rt}
	}
	client := &http.Client{Transport: rt, Timeout: timeout}
	if !cfg.FollowRedirects {
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	return &Endpoint{Name: name, Base: base, Client: client, HTTPConfig: cfg}, nil
}

// ViaGrafana returns an Endpoint for a datasource behind Grafana's datasource proxy, reusing grafana's client.
func ViaGrafana(name string, grafana *Endpoint, datasourceUID string) *Endpoint {
	return &Endpoint{
		Name:       name,
		Base:       grafana.Base.JoinPath("api/datasources/proxy/uid", datasourceUID),
		Client:     grafana.Client,
		HTTPConfig: grafana.HTTPConfig,
		Via:        "Grafana datasource " + datasourceUID,
	}
}

// URL returns the full URL for path under the endpoint's base, with query q.
func (e *Endpoint) URL(path string, q url.Values) *url.URL {
	u := e.Base.JoinPath(path)
	if len(q) > 0 {
		u.RawQuery = q.Encode()
	}
	return u
}

// Do sends a request to path under the base URL.
func (e *Endpoint) Do(ctx context.Context, method, path string, q url.Values, body io.Reader, contentType string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, e.URL(path, q).String(), body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Accept", "application/json")
	return e.Client.Do(req)
}

// GetJSON sends a GET to path and decodes a 2xx JSON response into out. Other statuses return an *HTTPError.
func (e *Endpoint) GetJSON(ctx context.Context, path string, q url.Values, out any) error {
	return e.DoJSON(ctx, http.MethodGet, path, q, nil, out)
}

// DoJSON sends a request with an optional JSON body and decodes a 2xx JSON response into out, if out is non-nil.
func (e *Endpoint) DoJSON(ctx context.Context, method, path string, q url.Values, in, out any) error {
	var body io.Reader
	contentType := ""
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
		contentType = "application/json"
	}
	resp, err := e.Do(ctx, method, path, q, body, contentType)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := CheckResponse(resp); err != nil {
		return err
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, MaxResponseBytes))
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, MaxResponseBytes)).Decode(out); err != nil {
		return &DecodeError{URL: resp.Request.URL.Redacted(), ContentType: resp.Header.Get("Content-Type"), Err: err}
	}
	return nil
}

// CheckResponse returns an *HTTPError for a non-2xx response, consuming a snippet of its body.
func CheckResponse(resp *http.Response) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return &HTTPError{
		URL:        resp.Request.URL.Redacted(),
		StatusCode: resp.StatusCode,
		Header:     resp.Header,
		Body:       b,
	}
}

// HTTPError is a non-2xx response.
type HTTPError struct {
	URL        string
	StatusCode int
	Header     http.Header
	// Body is the start of the response body.
	Body []byte
}

func (e *HTTPError) Error() string {
	msg := strings.TrimSpace(Message(e.Body))
	if msg == "" {
		return fmt.Sprintf("%s: %s", e.URL, http.StatusText(e.StatusCode))
	}
	return fmt.Sprintf("%s: %d %s: %s", e.URL, e.StatusCode, http.StatusText(e.StatusCode), msg)
}

// StatusCode returns the HTTP status of err, or 0 if it is not an *HTTPError.
func StatusCode(err error) int {
	if he, ok := errors.AsType[*HTTPError](err); ok {
		return he.StatusCode
	}
	return 0
}

// DecodeError means a 2xx response that wasn't the JSON expected, which usually means a wrong path.
type DecodeError struct {
	URL         string
	ContentType string
	Err         error
}

func (e *DecodeError) Error() string {
	return fmt.Sprintf("%s: unexpected response (%s): %v", e.URL, e.ContentType, e.Err)
}

func (e *DecodeError) Unwrap() error { return e.Err }

// Message extracts a human-readable error message from a response body: the "error" or "message"
// field of a JSON body, the title of an HTML page, or the text itself, shortened to one line.
func Message(body []byte) string {
	var v struct {
		Error   json.RawMessage `json:"error"`
		Message string          `json:"message"`
	}
	if json.Unmarshal(body, &v) == nil {
		var (
			s   string
			obj struct {
				Message string `json:"message"`
			}
		)
		switch {
		case json.Unmarshal(v.Error, &s) == nil && s != "":
			return oneLine(s)
		case json.Unmarshal(v.Error, &obj) == nil && obj.Message != "":
			return oneLine(obj.Message)
		case v.Message != "":
			return oneLine(v.Message)
		}
	}
	s := string(body)
	if i := strings.Index(strings.ToLower(s), "<title>"); i >= 0 {
		rest := s[i+len("<title>"):]
		if j := strings.Index(strings.ToLower(rest), "</title>"); j >= 0 {
			return oneLine(rest[:j])
		}
	}
	if strings.Contains(s, "<") {
		return ""
	}
	return oneLine(s)
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

type headerRoundTripper struct {
	header http.Header
	next   http.RoundTripper
}

func (rt *headerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	maps.Copy(req.Header, rt.header)
	return rt.next.RoundTrip(req)
}
