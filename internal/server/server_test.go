package server_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/server"
	"github.com/Scrin/detective/internal/testutil"
	"github.com/Scrin/detective/internal/tracing/tracingtest"
)

type fakeAPI struct {
	feedback, via []string
	levels        server.LogLevels
	overviews     []server.OverviewQuery
	limits        []int
	metricml      bool
	// pushed are the remote_write bodies taken; pushErr, what RemoteWrite says.
	pushed  [][]byte
	pushErr error
	// streamErr is what MetricMLStream says before sending; without it, it sends one event and waits for the end.
	streamErr error
	// alerts are the webhook bodies taken; alertsErr, what ReceiveAlerts says.
	alerts    [][]byte
	alertsErr error
}

func (a *fakeAPI) ReceiveAlerts(_ context.Context, body []byte) error {
	if a.alertsErr != nil {
		return a.alertsErr
	}
	a.alerts = append(a.alerts, body)
	return nil
}

func (a *fakeAPI) MetricMLStream(ctx context.Context, d server.WallDisplay, version int, pin server.JuryPin, out server.EventWriter) error {
	if a.streamErr != nil {
		return a.streamErr
	}
	ev := map[string]any{"display": displayOf(d), "layout": version, "pin_key": pin.Key, "pin_layout": pin.Layout, "pixel": pin.Pixel}
	if err := out.Event("wall", ev); err != nil {
		return err
	}
	<-ctx.Done()
	return nil
}

func (a *fakeAPI) RemoteWrite(_ context.Context, body []byte) error {
	if a.pushErr != nil {
		return a.pushErr
	}
	a.pushed = append(a.pushed, body)
	return nil
}

// Findings has two pages: the first, and one after the cursor "page2". Another cursor is refused.
func (a *fakeAPI) Findings(_ context.Context, _ time.Duration, after string, limit int) ([]server.Item, string, error) {
	a.limits = append(a.limits, limit)
	switch after {
	case "":
		return []server.Item{{Finding: finding.Finding{ID: "c@1"}}}, "page2", nil
	case "page2":
		return []server.Item{{Finding: finding.Finding{ID: "c@0"}}}, "", nil
	}
	return nil, "", fmt.Errorf("%w: after: not a cursor this API gave", server.ErrInvalid)
}

func (*fakeAPI) Finding(_ context.Context, id string) (server.Detail, error) {
	if id != "c@1" {
		return server.Detail{}, server.ErrNotFound
	}
	return server.Detail{Finding: server.Item{Finding: finding.Finding{ID: id}}, Case: map[string]int{"tool_calls": 1}}, nil
}

func (*fakeAPI) Candidates(context.Context, time.Duration) ([]server.CandidateItem, error) {
	return []server.CandidateItem{{ID: "c@1", Triage: server.TriageWaiting}}, nil
}

func (*fakeAPI) Candidate(_ context.Context, id string) (server.CandidateDetail, error) {
	if id != "c@1" {
		return server.CandidateDetail{}, server.ErrNotFound
	}
	return server.CandidateDetail{ShortID: "1234abcd", Triage: server.TriageWaiting}, nil
}

func (*fakeAPI) Settings(context.Context) any { return map[string]string{"timezone": "UTC"} }

func (*fakeAPI) StoreInfo(context.Context) (any, error) { return map[string]int{"days": 7}, nil }

func (*fakeAPI) Rules(context.Context) (any, error) { return map[string]int{"days": 30}, nil }

func (f *fakeAPI) Overview(_ context.Context, q server.OverviewQuery) (any, error) {
	if q.From == "someday" {
		return nil, fmt.Errorf("%w: from: want a date", server.ErrInvalid)
	}
	f.overviews = append(f.overviews, q)
	return map[string]int{"days": 30}, nil
}

func (f *fakeAPI) Feedback(_ context.Context, id, fb, _, via string) error {
	if id != "c@1" {
		return server.ErrNotFound
	}
	f.feedback, f.via = append(f.feedback, fb), append(f.via, via)
	return nil
}

func (f *fakeAPI) LogLevels() (server.LogState, error) {
	return server.LogState{Effective: f.levels}, nil
}

func (f *fakeAPI) SetLogLevels(l server.LogLevels, via string) (server.LogState, error) {
	if l.Level == "verbose" {
		return server.LogState{}, fmt.Errorf("%w: unknown log level", server.ErrInvalid)
	}
	f.levels, f.via = l, append(f.via, via)
	return f.LogLevels()
}

func (f *fakeAPI) ResetLogLevels(via string) (server.LogState, error) {
	f.levels, f.via = server.LogLevels{Level: "info"}, append(f.via, via)
	return f.LogLevels()
}

// displayOf writes a display as the group-by label and the groups shown, "all" for every one: "host|a,", for one.
func displayOf(d server.WallDisplay) string {
	only := "all"
	if d.Only != nil {
		only = strings.Join(d.Only, ",")
	}
	return d.GroupBy + "|" + only
}

// MetricMLWall and MetricMLJury echo what they were asked, or are unavailable without the models.
func (f *fakeAPI) MetricMLWall(d server.WallDisplay, version int) (any, error) {
	if !f.metricml {
		return nil, fmt.Errorf("%w: no models here", server.ErrUnavailable)
	}
	return map[string]any{"display": displayOf(d), "layout": version}, nil
}

func (f *fakeAPI) MetricMLOverview(context.Context) (any, error) {
	if !f.metricml {
		return nil, fmt.Errorf("%w: no models here", server.ErrUnavailable)
	}
	return map[string]string{"overview": "yes"}, nil
}

func (f *fakeAPI) MetricMLSeries(_ context.Context, key string) (any, error) {
	if key == "missing" {
		return nil, fmt.Errorf("%w: no series %s", server.ErrNotFound, key)
	}
	return map[string]string{"key": key}, nil
}

func (f *fakeAPI) MetricMLPixel(d server.WallDisplay, version, pixel int) (any, error) {
	if !f.metricml {
		return nil, fmt.Errorf("%w: no models here", server.ErrUnavailable)
	}
	if version != 7 {
		return nil, fmt.Errorf("%w: laid out again", server.ErrNotFound)
	}
	return map[string]any{"display": displayOf(d), "layout": version, "pixel": pixel}, nil
}

func (f *fakeAPI) MetricMLJury(d server.WallDisplay, pin server.JuryPin) (any, error) {
	if !f.metricml {
		return nil, fmt.Errorf("%w: no models here", server.ErrUnavailable)
	}
	return map[string]any{"display": displayOf(d), "key": pin.Key, "layout": pin.Layout, "pixel": pin.Pixel}, nil
}

func start(t *testing.T, cfg config.Server, api server.API, ui http.Handler) string {
	t.Helper()
	cfg.Listen = "127.0.0.1:0"
	s, err := server.New(cfg, prometheus.NewRegistry(), func() error { return nil }, func() any { return map[string]string{"phase": "running"} }, api, ui, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	scheme := "http"
	if cfg.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + s.Addr()
}

// status sends a request, with a body as JSON, and returns the response's status code.
func status(t *testing.T, c *http.Client, method, url, token, body string) int {
	t.Helper()
	return send(t, c, method, url, token, body, nil).StatusCode
}

// send sends a request, with a body as JSON unless header sets another Content-Type, and returns the response with
// its body read into Body.
func send(t *testing.T, c *http.Client, method, url, token, body string, header map[string]string) *response {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	if h, ok := header["Host"]; ok {
		req.Host = h
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return &response{Response: resp, Body: string(b)}
}

type response struct {
	*http.Response
	Body string
}

func TestBearerAuthAndAPI(t *testing.T) {
	dir := t.TempDir()
	token := testutil.WriteFile(t, dir, "token", []byte("s3cret\n"))
	api := &fakeAPI{}
	base := start(t, config.Server{Auth: &config.ServerAuth{BearerTokenFile: token}}, api, nil)
	c := http.DefaultClient
	for _, tc := range []struct {
		method, path, token, body string
		want                      int
	}{
		{"GET", "/healthz", "", "", 200},
		{"GET", "/api/status", "", "", 401},
		{"GET", "/api/status", "wrong", "", 401},
		{"GET", "/api/status", "s3cret", "", 200},
		{"GET", "/status", "s3cret", "", 404},
		{"GET", "/", "s3cret", "", 404},
		{"GET", "/api/nope", "s3cret", "", 404},
		{"GET", "/api/settings", "s3cret", "", 200},
		{"GET", "/metrics", "", "", 401},
		{"GET", "/api/findings", "s3cret", "", 200},
		{"GET", "/api/findings/c@1", "s3cret", "", 200},
		{"GET", "/api/findings/nope", "s3cret", "", 404},
		{"GET", "/api/findings?since=yesterday", "s3cret", "", 400},
		{"GET", "/api/findings?limit=0", "s3cret", "", 400},
		{"GET", "/api/findings?after=nonsense", "s3cret", "", 400},
		{"GET", "/api/candidates?since=24h", "s3cret", "", 200},
		{"GET", "/api/candidates?since=-1h", "s3cret", "", 400},
		{"GET", "/api/candidates", "", "", 401},
		{"GET", "/api/candidates/c@1", "s3cret", "", 200},
		{"GET", "/api/candidates/nope", "s3cret", "", 404},
		{"POST", "/api/findings/c@1/feedback", "s3cret", `{"feedback": "maybe"}`, 400},
		{"POST", "/api/findings/c@1/feedback", "s3cret", `{"feedback": "noise", "note": "nightly job"}`, 204},
		{"POST", "/api/findings/nope/feedback", "s3cret", `{"feedback": "noise"}`, 404},
	} {
		if got := status(t, c, tc.method, base+tc.path, tc.token, tc.body); got != tc.want {
			t.Errorf("%s %s with %q: %d, want %d", tc.method, tc.path, tc.token, got, tc.want)
		}
	}
	if len(api.feedback) != 1 || api.feedback[0] != "noise" {
		t.Errorf("feedback = %v", api.feedback)
	}
	open := false
	base = start(t, config.Server{Auth: &config.ServerAuth{BearerTokenFile: token}, MetricsAuth: &open}, nil, nil)
	if got := status(t, c, "GET", base+"/metrics", "", ""); got != 200 {
		t.Errorf("/metrics with metrics_auth false: %d", got)
	}
}

// TestFindingsPages: a page with another after it links to it, keeping the request's other parameters; the last
// page links nowhere.
func TestFindingsPages(t *testing.T) {
	api := &fakeAPI{}
	base := start(t, config.Server{}, api, nil)
	res, err := http.Get(base + "/api/findings?since=24h&limit=1")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if got, want := res.Header.Get("Link"), `</api/findings?after=page2&limit=1&since=24h>; rel="next"`; got != want {
		t.Errorf("Link = %q, want %q", got, want)
	}
	res, err = http.Get(base + "/api/findings?since=24h&limit=1&after=page2")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if got := res.Header.Get("Link"); got != "" || res.StatusCode != http.StatusOK {
		t.Errorf("the last page: %d, Link %q", res.StatusCode, got)
	}
	if !slices.Equal(api.limits, []int{1, 1}) {
		t.Errorf("limits passed on: %v", api.limits)
	}
}

// TestOverviewQuery reads the overview's period and prompt version from the query: a date before a duration, and
// neither for all time; a duration or date it can't read is refused.
func TestOverviewQuery(t *testing.T) {
	api := &fakeAPI{}
	base := start(t, config.Server{}, api, nil)
	for _, q := range []string{"?since=720h&prompt=triage/9", "?from=2026-11-01&since=24h", ""} {
		if got := status(t, http.DefaultClient, "GET", base+"/api/overview"+q, "", ""); got != 200 {
			t.Errorf("%q: %d", q, got)
		}
	}
	want := []server.OverviewQuery{{Since: 720 * time.Hour, Prompt: "triage/9"}, {From: "2026-11-01"}, {}}
	if !slices.Equal(api.overviews, want) {
		t.Errorf("queries = %+v, want %+v", api.overviews, want)
	}
	for _, q := range []string{"?since=forever", "?since=-1h", "?from=someday"} {
		if got := status(t, http.DefaultClient, "GET", base+"/api/overview"+q, "", ""); got != 400 {
			t.Errorf("%q: %d, want 400", q, got)
		}
	}
}

func TestClientCertificates(t *testing.T) {
	ca := testutil.NewCA(t, "detective")
	dir := t.TempDir()
	certFile, keyFile := ca.Server(t).WriteFiles(t, dir, "server")
	caFile := testutil.WriteFile(t, dir, "ca.pem", ca.PEM)
	base := start(t, config.Server{TLS: &config.ServerTLS{CertFile: certFile, KeyFile: keyFile, ClientCAFile: caFile}}, nil, nil)
	anon := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: ca.Pool(), MinVersion: tls.VersionTLS12}}}
	withCert := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
		RootCAs: ca.Pool(), Certificates: []tls.Certificate{ca.Client(t, "ops", testutil.ECDSAP256, time.Hour).TLS}, MinVersion: tls.VersionTLS12,
	}}}
	if got := status(t, anon, "GET", base+"/healthz", "", ""); got != 200 {
		t.Errorf("/healthz without a client certificate: %d, want 200 for container health checks", got)
	}
	if got := status(t, anon, "GET", base+"/api/status", "", ""); got != 401 {
		t.Errorf("/api/status without a client certificate: %d, want 401", got)
	}
	if got := status(t, withCert, "GET", base+"/api/status", "", ""); got != 200 {
		t.Errorf("/api/status with a client certificate: %d, want 200", got)
	}
}

// TestFeedbackFromBrowsers checks that a page on another site can't give feedback with the browser's credentials:
// it can send neither JSON without a preflight nor a same-site Sec-Fetch-Site.
func TestFeedbackFromBrowsers(t *testing.T) {
	api := &fakeAPI{}
	base := start(t, config.Server{}, api, nil)
	url := base + "/api/findings/c@1/feedback"
	body := `{"feedback": "useful"}`
	for _, tc := range []struct {
		name   string
		header map[string]string
		want   int
	}{
		{"a form post", map[string]string{"Content-Type": "text/plain"}, 415},
		{"a cross-site fetch", map[string]string{"Sec-Fetch-Site": "cross-site"}, 403},
		{"the web UI", map[string]string{"Sec-Fetch-Site": "same-origin", "Content-Type": "application/json; charset=utf-8", "X-Detective-Client": "web-ui"}, 204},
		{"a script", nil, 204},
	} {
		if got := send(t, http.DefaultClient, "POST", url, "", body, tc.header).StatusCode; got != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, got, tc.want)
		}
	}
	if len(api.feedback) != 2 || api.via[0] != "web UI" || api.via[1] != "API" {
		t.Errorf("feedback = %v via %v, want two recorded, from the web UI and the API", api.feedback, api.via)
	}
}

// TestLogLevels checks /api/log: reading, changing and resetting the levels, with a request it can't take refused,
// and a change refused from another site.
// TestMetricMLDisplays: the displays' endpoints pass their layout and pixel on, -1 when missing, and the display: the
// group-by label, job's when missing, and the groups shown, each only once, an empty one for the series without the
// label, every group when none; refuse anything but whole numbers and labels' names; and are 501 where the models
// don't run.
func TestMetricMLDisplays(t *testing.T) {
	api := &fakeAPI{}
	base := start(t, config.Server{}, api, nil)
	c := http.DefaultClient
	if r := send(t, c, "GET", base+"/api/metricml/wall", "", "", nil); r.StatusCode != http.StatusNotImplemented || !strings.Contains(r.Body, "no models") {
		t.Errorf("without the models: %d %s", r.StatusCode, r.Body)
	}
	api.metricml = true
	for path, want := range map[string]string{
		"/api/metricml/wall":                                              `"layout": -1`,
		"/api/metricml/wall?layout=7":                                     `"layout": 7`,
		"/api/metricml/jury?layout=7&pixel=1234":                          `"pixel": 1234`,
		"/api/metricml/jury":                                              `"pixel": -1`,
		"/api/metricml/jury?key=load%2Chost%3Da":                          `"key": "load,host=a"`,
		"/api/metricml/pixel?layout=7&pixel=12":                           `"pixel": 12`,
		"/api/metricml/wall?layout=7&group=host&only=a.example.com&only=": `"display": "host|a.example.com,"`,
		"/api/metricml/wall?group=-":                                      `"display": "-|all"`,
		"/api/metricml/wall?only=app":                                     `"display": "|app"`,
		"/api/metricml/jury?group=host&only=b":                            `"display": "host|b"`,
		"/api/metricml/pixel?layout=7&pixel=12&group=host":                `"display": "host|all"`,
		"/api/metricml/jury?layout=7&pixel=3":                             `"display": "|all"`,
	} {
		if r := send(t, c, "GET", base+path, "", "", nil); r.StatusCode != http.StatusOK || !strings.Contains(r.Body, want) {
			t.Errorf("%s: %d %s, want %s", path, r.StatusCode, r.Body, want)
		}
	}
	for _, path := range []string{
		"/api/metricml/wall?layout=x", "/api/metricml/jury?pixel=-3", "/api/metricml/series", "/api/metricml/pixel?layout=7",
		"/api/metricml/wall?group=a-b", "/api/metricml/jury?group=%7Bjob%7D", "/api/metricml/pixel?layout=7&pixel=1&group=1x",
	} {
		if r := send(t, c, "GET", base+path, "", "", nil); r.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", path, r.StatusCode)
		}
	}
	// At most 1,000 groups named.
	only := strings.Repeat("&only=g", 1000)
	if r := send(t, c, "GET", base+"/api/metricml/wall?group=host"+only, "", "", nil); r.StatusCode != http.StatusOK {
		t.Errorf("1,000 groups: %d %s", r.StatusCode, r.Body)
	}
	if r := send(t, c, "GET", base+"/api/metricml/jury?group=host"+only+"&only=h", "", "", nil); r.StatusCode != http.StatusBadRequest || !strings.Contains(r.Body, "at most 1000") {
		t.Errorf("1,001 groups: %d %s, want 400", r.StatusCode, r.Body)
	}
	if r := send(t, c, "GET", base+"/api/metricml", "", "", nil); r.StatusCode != http.StatusOK || !strings.Contains(r.Body, "overview") {
		t.Errorf("overview: %d %s", r.StatusCode, r.Body)
	}
	// A key holds commas and equals signs, escaped in the URL.
	if r := send(t, c, "GET", base+"/api/metricml/series?key="+url.QueryEscape(`cpu,host=a`), "", "", nil); r.StatusCode != http.StatusOK || !strings.Contains(r.Body, `"key": "cpu,host=a"`) {
		t.Errorf("series: %d %s", r.StatusCode, r.Body)
	}
	if r := send(t, c, "GET", base+"/api/metricml/pixel?layout=6&pixel=12", "", "", nil); r.StatusCode != http.StatusNotFound {
		t.Errorf("a pixel of a layout gone: %d, want 404", r.StatusCode)
	}
	if r := send(t, c, "GET", base+"/api/metricml/series?key=missing", "", "", nil); r.StatusCode != http.StatusNotFound {
		t.Errorf("a series not modelled: %d, want 404", r.StatusCode)
	}
}

// TestRemoteWrite: POST /api/v1/write takes remote_write 1.0 behind auth: 204 when taken; 415 for another encoding or
// version; 413 for a body over its limit; and what the API says, as 404, 400, 413 or 503, so Prometheus sends again
// only what's worth sending again.
func TestRemoteWrite(t *testing.T) {
	cfg := config.Server{Auth: &config.ServerAuth{BearerTokenFile: testutil.WriteFile(t, t.TempDir(), "token", []byte("s3cret\n"))}}
	api := &fakeAPI{}
	url := start(t, cfg, api, nil) + "/api/v1/write"
	c := &http.Client{}
	rw := map[string]string{"Content-Encoding": "snappy", "Content-Type": "application/x-protobuf", "X-Prometheus-Remote-Write-Version": "0.1.0"}
	if r := send(t, c, "POST", url, "", "body", rw); r.StatusCode != http.StatusUnauthorized {
		t.Errorf("without the token: %d", r.StatusCode)
	}
	if r := send(t, c, "POST", url, "s3cret", "body", rw); r.StatusCode != http.StatusNoContent || len(api.pushed) != 1 || string(api.pushed[0]) != "body" {
		t.Errorf("a push: %d %q, taken %q", r.StatusCode, r.Body, api.pushed)
	}
	v2 := map[string]string{"Content-Encoding": "snappy", "Content-Type": "application/x-protobuf;proto=io.prometheus.write.v2.Request"}
	plain := map[string]string{"Content-Type": "application/x-protobuf"}
	for name, h := range map[string]map[string]string{"version 2": v2, "not snappy": plain} {
		if r := send(t, c, "POST", url, "s3cret", "body", h); r.StatusCode != http.StatusUnsupportedMediaType {
			t.Errorf("%s: %d", name, r.StatusCode)
		}
	}
	if r := send(t, c, "POST", url, "s3cret", strings.Repeat("x", 10<<20+1), rw); r.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("over 10 MB: %d", r.StatusCode)
	}
	for _, tc := range []struct {
		err  error
		want int
	}{
		{fmt.Errorf("%w: off", server.ErrNotFound), http.StatusNotFound},
		{fmt.Errorf("%w: not snappy", server.ErrInvalid), http.StatusBadRequest},
		{fmt.Errorf("%w: decodes too large", server.ErrTooLarge), http.StatusRequestEntityTooLarge},
		{fmt.Errorf("%w: decoding others", server.ErrBusy), http.StatusServiceUnavailable},
	} {
		api.pushErr = tc.err
		if r := send(t, c, "POST", url, "s3cret", "body", rw); r.StatusCode != tc.want {
			t.Errorf("%v: %d, want %d", tc.err, r.StatusCode, tc.want)
		}
	}
}

// TestPushAuth: server.push_auth's credential pushes and does nothing else; server.auth's still pushes; with
// push_auth alone, pushes need it while the rest stays open; an unreadable push_auth file doesn't lock out auth's
// credential; and a client certificate is still required when the server asks for them.
func TestPushAuth(t *testing.T) {
	dir := t.TempDir()
	main := &config.ServerAuth{BearerTokenFile: testutil.WriteFile(t, dir, "token", []byte("s3cret\n"))}
	pushFile := testutil.WriteFile(t, dir, "push", []byte("pushpw\n"))
	push := &config.ServerAuth{BasicAuth: &config.ServerBasicAuth{Username: "prometheus", PasswordFile: pushFile}}
	rw := map[string]string{"Content-Encoding": "snappy", "Content-Type": "application/x-protobuf"}
	basic := func(header map[string]string, user, pass string) map[string]string {
		h := maps.Clone(header)
		if h == nil {
			h = map[string]string{}
		}
		h["Authorization"] = "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
		return h
	}
	both := start(t, config.Server{Auth: main, PushAuth: push}, &fakeAPI{}, nil)
	alone := start(t, config.Server{PushAuth: push}, &fakeAPI{}, nil)
	c := &http.Client{}
	for _, tc := range []struct {
		name, base, method, path, token, body string
		header                                map[string]string
		want                                  int
	}{
		{"a push with push_auth's", both, "POST", "/api/v1/write", "", "body", basic(rw, "prometheus", "pushpw"), 204},
		{"a push with auth's", both, "POST", "/api/v1/write", "s3cret", "body", rw, 204},
		{"a push without a credential", both, "POST", "/api/v1/write", "", "body", rw, 401},
		{"a push with a wrong password", both, "POST", "/api/v1/write", "", "body", basic(rw, "prometheus", "nope"), 401},
		{"the status with push_auth's", both, "GET", "/api/status", "", "", basic(nil, "prometheus", "pushpw"), 401},
		{"findings with push_auth's", both, "GET", "/api/findings", "", "", basic(nil, "prometheus", "pushpw"), 401},
		{"log levels with push_auth's", both, "PUT", "/api/log", "", `{"level": "trace"}`, basic(nil, "prometheus", "pushpw"), 401},
		{"metrics with push_auth's", both, "GET", "/metrics", "", "", basic(nil, "prometheus", "pushpw"), 401},
		{"the status with auth's", both, "GET", "/api/status", "s3cret", "", nil, 200},
		{"a push to push_auth alone, without it", alone, "POST", "/api/v1/write", "", "body", rw, 401},
		{"a push to push_auth alone, with it", alone, "POST", "/api/v1/write", "", "body", basic(rw, "prometheus", "pushpw"), 204},
		{"the status beside push_auth alone", alone, "GET", "/api/status", "", "", nil, 200},
	} {
		if r := send(t, c, tc.method, tc.base+tc.path, tc.token, tc.body, tc.header); r.StatusCode != tc.want {
			t.Errorf("%s: %d %q, want %d", tc.name, r.StatusCode, r.Body, tc.want)
		}
	}

	// A push_auth file that can't be read: auth's credential still pushes; without it, the server says it can't read
	// its credential rather than refusing the client.
	gone := &config.ServerAuth{BearerTokenFile: dir + "/missing"}
	broken := start(t, config.Server{Auth: main, PushAuth: gone}, &fakeAPI{}, nil)
	if r := send(t, c, "POST", broken+"/api/v1/write", "s3cret", "body", rw); r.StatusCode != http.StatusNoContent {
		t.Errorf("auth's credential beside an unreadable push_auth: %d", r.StatusCode)
	}
	if r := send(t, c, "POST", broken+"/api/v1/write", "", "body", rw); r.StatusCode != http.StatusInternalServerError {
		t.Errorf("no credential beside an unreadable push_auth: %d, want 500", r.StatusCode)
	}

	// Client certificates still come first.
	ca := testutil.NewCA(t, "detective")
	certFile, keyFile := ca.Server(t).WriteFiles(t, dir, "server")
	caFile := testutil.WriteFile(t, dir, "ca.pem", ca.PEM)
	certs := start(t, config.Server{TLS: &config.ServerTLS{CertFile: certFile, KeyFile: keyFile, ClientCAFile: caFile}, PushAuth: push}, &fakeAPI{}, nil)
	anon := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: ca.Pool(), MinVersion: tls.VersionTLS12}}}
	withCert := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
		RootCAs: ca.Pool(), Certificates: []tls.Certificate{ca.Client(t, "prometheus", testutil.ECDSAP256, time.Hour).TLS}, MinVersion: tls.VersionTLS12,
	}}}
	if r := send(t, anon, "POST", certs+"/api/v1/write", "", "body", basic(rw, "prometheus", "pushpw")); r.StatusCode != http.StatusUnauthorized {
		t.Errorf("a push with push_auth's credential and no client certificate: %d, want 401", r.StatusCode)
	}
	if r := send(t, withCert, "POST", certs+"/api/v1/write", "", "body", basic(rw, "prometheus", "pushpw")); r.StatusCode != http.StatusNoContent {
		t.Errorf("a push with both: %d, want 204", r.StatusCode)
	}
}

// TestAlertsWebhook: POST /api/alertmanager takes JSON behind server.alerts_auth's credential, which nothing else
// takes, or server.auth's; 204 when taken; 415 for another type, 413 over its limit; and what the API says, as 400,
// 404 or 503, so Alertmanager sends again only what's worth sending again.
func TestAlertsWebhook(t *testing.T) {
	dir := t.TempDir()
	main := &config.ServerAuth{BearerTokenFile: testutil.WriteFile(t, dir, "token", []byte("s3cret\n"))}
	am := &config.ServerAuth{BearerTokenFile: testutil.WriteFile(t, dir, "am", []byte("amtoken\n"))}
	api := &fakeAPI{}
	base := start(t, config.Server{Auth: main, AlertsAuth: am}, api, nil)
	url := base + "/api/alertmanager"
	c := &http.Client{}
	js := map[string]string{"Content-Type": "application/json"}
	body := `{"version":"4","alerts":[]}`
	for _, tc := range []struct {
		name, method, url, token, body string
		header                         map[string]string
		want                           int
	}{
		{"with alerts_auth's", "POST", url, "amtoken", body, js, http.StatusNoContent},
		{"with auth's", "POST", url, "s3cret", body, js, http.StatusNoContent},
		{"without a credential", "POST", url, "", body, js, http.StatusUnauthorized},
		{"alerts_auth's on the status", "GET", base + "/api/status", "amtoken", "", nil, http.StatusUnauthorized},
		{"alerts_auth's on a push", "POST", base + "/api/v1/write", "amtoken", "x", map[string]string{"Content-Encoding": "snappy", "Content-Type": "application/x-protobuf"}, http.StatusUnauthorized},
		{"not JSON", "POST", url, "amtoken", body, map[string]string{"Content-Type": "text/plain"}, http.StatusUnsupportedMediaType},
		{"over the limit", "POST", url, "amtoken", strings.Repeat("x", 8<<20+1), js, http.StatusRequestEntityTooLarge},
	} {
		if r := send(t, c, tc.method, tc.url, tc.token, tc.body, tc.header); r.StatusCode != tc.want {
			t.Errorf("%s: %d %q, want %d", tc.name, r.StatusCode, r.Body, tc.want)
		}
	}
	if len(api.alerts) != 2 || string(api.alerts[0]) != body {
		t.Errorf("taken: %q", api.alerts)
	}
	for _, tc := range []struct {
		err  error
		want int
	}{
		{fmt.Errorf("%w: alerts.enabled is off", server.ErrNotFound), http.StatusNotFound},
		{fmt.Errorf("%w: no alertname", server.ErrInvalid), http.StatusBadRequest},
		{fmt.Errorf("%w: the store can't keep them", server.ErrBusy), http.StatusServiceUnavailable},
	} {
		api.alertsErr = tc.err
		if r := send(t, c, "POST", url, "amtoken", body, js); r.StatusCode != tc.want {
			t.Errorf("%v: %d, want %d", tc.err, r.StatusCode, tc.want)
		}
	}
}

func TestLogLevels(t *testing.T) {
	api := &fakeAPI{levels: server.LogLevels{Level: "info"}}
	base := start(t, config.Server{}, api, nil)
	c := http.DefaultClient
	if r := send(t, c, "GET", base+"/api/log", "", "", nil); r.StatusCode != http.StatusOK || !strings.Contains(r.Body, `"level": "info"`) {
		t.Errorf("GET /api/log: %d %s", r.StatusCode, r.Body)
	}
	if r := send(t, c, "PUT", base+"/api/log", "", `{"level": "debug", "components": {"llm": "trace"}, "for": "30m"}`, nil); r.StatusCode != http.StatusOK ||
		api.levels.Level != "debug" || api.levels.Components["llm"] != "trace" || api.levels.For != "30m" {
		t.Errorf("PUT /api/log: %d %s, levels %+v", r.StatusCode, r.Body, api.levels)
	}
	for _, tc := range []struct {
		method, body string
		header       map[string]string
		want         int
	}{
		{"PUT", `{"level": "verbose"}`, nil, http.StatusBadRequest},
		{"PUT", `not json`, nil, http.StatusBadRequest},
		{"PUT", `{"level": "debug"}`, map[string]string{"Content-Type": "text/plain"}, http.StatusUnsupportedMediaType},
		{"PUT", `{"level": "debug"}`, map[string]string{"Sec-Fetch-Site": "cross-site"}, http.StatusForbidden},
		{"DELETE", "", map[string]string{"Sec-Fetch-Site": "cross-site"}, http.StatusForbidden},
		{"DELETE", "", map[string]string{"X-Detective-Client": "web-ui"}, http.StatusOK},
	} {
		if got := send(t, c, tc.method, base+"/api/log", "", tc.body, tc.header).StatusCode; got != tc.want {
			t.Errorf("%s /api/log %q %v: %d, want %d", tc.method, tc.body, tc.header, got, tc.want)
		}
	}
	if api.levels.Level != "info" || api.via[len(api.via)-1] != "web UI" {
		t.Errorf("after the reset: %+v via %v", api.levels, api.via)
	}
}

// TestHosts: without auth, Detective answers only its own names: IP addresses, names without a dot or in local
// domains, external_url's and allowed_hosts; another name, as a page that rebound its own name to Detective's address
// sends, is refused and counted, with a WARN once a minute. With auth, or allowed_hosts "*", every name is answered.
func TestHosts(t *testing.T) {
	var buf bytes.Buffer
	levels, _ := logging.ParseLevels("info", nil)
	log, _, err := logging.New(logging.Options{Writer: &buf, Levels: levels})
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Server{Listen: "127.0.0.1:0", ExternalURL: "https://detective.example.com", AllowedHosts: []string{"ops.example.org"}}
	reg := prometheus.NewRegistry()
	s, err := server.New(cfg, reg, func() error { return nil }, func() any { return nil }, &fakeAPI{}, nil, log)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	base := "http://" + s.Addr()
	for _, host := range []string{
		"", "127.0.0.1:8080", "[::1]:8080", "10.0.0.7", "localhost:8080", "detective:8080", "detective.", "app.localhost",
		"detective.monitoring.svc", "detective.monitoring.svc.cluster.local", "detective.internal", "detective.home.arpa", "nas.lan",
		"detective.example.com", "DETECTIVE.Example.com.:443", "ops.example.org:8443",
	} {
		if r := send(t, http.DefaultClient, "GET", base+"/api/status", "", "", map[string]string{"Host": host}); r.StatusCode != http.StatusOK {
			t.Errorf("host %q: %d %s, want 200", host, r.StatusCode, r.Body)
		}
	}
	for _, host := range []string{"rebound.example.net", "rebound.example.net.:8080", "example.com", "detective.example.com.evil.example"} {
		if r := send(t, http.DefaultClient, "GET", base+"/api/findings", "", "", map[string]string{"Host": host}); r.StatusCode != http.StatusForbidden ||
			!strings.Contains(r.Body, "server.allowed_hosts") {
			t.Errorf("host %q: %d %s, want 403", host, r.StatusCode, r.Body)
		}
	}
	if n := strings.Count(buf.String(), `"msg":"unknown hosts"`); n != 1 || !strings.Contains(buf.String(), `"last_host":"rebound.example.net"`) {
		t.Errorf("%d WARNs, want 1 naming the host: %s", n, buf.String())
	}
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	refused := map[string]float64{}
	for _, mf := range mfs {
		if mf.GetName() == "detective_auth_refused_total" {
			for _, m := range mf.GetMetric() {
				refused[m.GetLabel()[0].GetValue()] = m.GetCounter().GetValue()
			}
		}
	}
	if len(refused) != 4 || refused["unknown host"] != 4 || refused["no credential"]+refused["wrong credential"]+refused["no client certificate"] != 0 {
		t.Errorf("refused %v, want 4 unknown hosts, and every reason's series there from the start", refused)
	}

	token := testutil.WriteFile(t, t.TempDir(), "token", []byte("s3cret\n"))
	for _, cfg := range []config.Server{{Auth: &config.ServerAuth{BearerTokenFile: token}}, {AllowedHosts: []string{"*"}}} {
		base := start(t, cfg, &fakeAPI{}, nil)
		if r := send(t, http.DefaultClient, "GET", base+"/api/status", "s3cret", "", map[string]string{"Host": "rebound.example.net"}); r.StatusCode != http.StatusOK {
			t.Errorf("%+v, another name: %d %s, want 200", cfg, r.StatusCode, r.Body)
		}
	}
}

// TestRequestLog checks that requests are logged at DEBUG, health checks and scrapes only at TRACE, and refused
// credentials with their reason; wrong credentials are counted, and a WARN says so once a minute.
func TestRequestLog(t *testing.T) {
	var buf bytes.Buffer
	levels, _ := logging.ParseLevels("debug", nil)
	log, _, err := logging.New(logging.Options{Writer: &buf, Levels: levels})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	token := testutil.WriteFile(t, dir, "token", []byte("s3cret\n"))
	cfg := config.Server{Listen: "127.0.0.1:0", Auth: &config.ServerAuth{BearerTokenFile: token}, MetricsAuth: new(false)}
	reg := prometheus.NewRegistry()
	s, err := server.New(cfg, reg, func() error { return nil }, func() any { return nil }, &fakeAPI{}, nil, log)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })
	base := "http://" + s.Addr()
	status(t, http.DefaultClient, "GET", base+"/healthz", "", "")
	status(t, http.DefaultClient, "GET", base+"/metrics", "", "")
	status(t, http.DefaultClient, "GET", base+"/api/findings", "s3cret", "")
	status(t, http.DefaultClient, "GET", base+"/api/findings", "wrong", "")
	buf2 := buf.Len()
	status(t, http.DefaultClient, "GET", base+"/api/status", "wrong", "")
	if strings.Contains(buf.String()[buf2:], "wrong credentials") {
		t.Error("a second WARN within the minute")
	}
	buf.Truncate(buf2)
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	refused := 0.0
	for _, mf := range mfs {
		if mf.GetName() == "detective_auth_refused_total" {
			for _, m := range mf.GetMetric() {
				refused += m.GetCounter().GetValue()
			}
		}
	}
	if refused != 2 {
		t.Errorf("detective_auth_refused_total = %v, want 2", refused)
	}
	requests := requestCounts(t, reg)
	if want := map[string]float64{"200 /healthz": 1, "200 /metrics": 1, "200 /api/findings": 1, "401 /api/findings": 1, "401 /api/status": 1}; !maps.Equal(requests, want) {
		t.Errorf("detective_http_requests_total = %v, want %v", requests, want)
	}
	var got []string
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("%q: %v", l, err)
		}
		got = append(got, fmt.Sprintf("%s %v %v %v", m["msg"], m["path"], m["status"], m["reason"]))
	}
	want := []string{
		"request /api/findings 200 <nil>", "auth refused /api/findings <nil> wrong credential", "wrong credentials <nil> <nil> <nil>",
		"request /api/findings 401 <nil>",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("log = %v, want %v", got, want)
	}
}

// TestWebUI checks the URL layout with the web UI on: /metrics, /healthz and /api as they are, the UI on every
// other path, behind the same auth as /api.
func TestWebUI(t *testing.T) {
	dir := t.TempDir()
	password := testutil.WriteFile(t, dir, "password", []byte("s3cret\n"))
	ui := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("the UI")) })
	auth := &config.ServerAuth{BasicAuth: &config.ServerBasicAuth{Username: "ops", PasswordFile: password}}
	open := false
	base := start(t, config.Server{Auth: auth, MetricsAuth: &open, WebUI: true}, &fakeAPI{}, ui)
	get := func(path string, basic bool) *response {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, base+path, nil)
		if basic {
			req.SetBasicAuth("ops", "s3cret")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return &response{Response: resp, Body: string(b)}
	}
	for _, path := range []string{"/", "/findings/3825ad4d", "/status"} {
		if r := get(path, true); r.StatusCode != http.StatusOK || r.Body != "the UI" {
			t.Errorf("%s: %d %q, want the UI", path, r.StatusCode, r.Body)
		}
	}
	if r := get("/", false); r.StatusCode != http.StatusUnauthorized || r.Header.Get("WWW-Authenticate") == "" {
		t.Errorf("the UI without credentials: %d, want 401 with a Basic challenge for the browser", r.StatusCode)
	}
	if r := get("/api/nope", true); r.StatusCode != http.StatusNotFound || r.Body == "the UI" {
		t.Errorf("/api/nope: %d %q, want a 404 from the API, not the UI", r.StatusCode, r.Body)
	}
	if r := get("/metrics", false); r.StatusCode != http.StatusOK || r.Body == "the UI" {
		t.Errorf("/metrics: %d, want the metrics", r.StatusCode)
	}
	if r := get("/healthz", false); r.StatusCode != http.StatusOK || r.Body != "ok\n" {
		t.Errorf("/healthz: %d %q", r.StatusCode, r.Body)
	}
	if r := get("/api/status", true); r.Header.Get("X-Content-Type-Options") != "nosniff" || r.Header.Get("Referrer-Policy") != "no-referrer" {
		t.Errorf("headers = %v, want nosniff and no-referrer on every response", r.Header)
	}
	if _, err := server.New(config.Server{WebUI: true}, prometheus.NewRegistry(), nil, nil, nil, nil, nil); err == nil || !strings.Contains(err.Error(), "-tags embed") {
		t.Errorf("web_ui in a build without the UI: %v, want an error that says how to build it", err)
	}
}

// TestTraced continues the trace a reverse proxy sends, in a SERVER span named by the route, and leaves health
// checks and scrapes untraced.
func TestTraced(t *testing.T) {
	rec := tracingtest.Record(t)
	base := start(t, config.Server{}, &fakeAPI{}, nil)
	get := func(path, traceparent string) {
		t.Helper()
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, base+path, nil)
		if traceparent != "" {
			req.Header.Set("Traceparent", traceparent)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	get("/api/findings/c@1", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	get("/healthz", "")
	get("/metrics", "")
	ended := rec.Ended()
	if len(ended) != 1 {
		t.Fatalf("spans: %v; want one, for the API request", ended)
	}
	s := ended[0]
	if s.Name() != "GET /api/findings/{id}" || s.SpanKind() != trace.SpanKindServer || tracingtest.Attr(s, "http.route") != "/api/findings/{id}" ||
		tracingtest.Attr(s, "http.response.status_code") != "200" {
		t.Errorf("span %q, kind %v, attributes %v", s.Name(), s.SpanKind(), s.Attributes())
	}
	if s.SpanContext().TraceID().String() != "4bf92f3577b34da6a3ce929d0e0e4736" || s.Parent().SpanID().String() != "00f067aa0ba902b7" || !s.Parent().IsRemote() {
		t.Errorf("the span doesn't continue the proxy's trace: parent %v", s.Parent())
	}
}

// leftAPI's reads wait until their request is cancelled, then fail with err, or with the cancellation.
type leftAPI struct {
	*fakeAPI
	reading chan struct{}
	err     error
}

func (a *leftAPI) wait(ctx context.Context) error {
	a.reading <- struct{}{}
	<-ctx.Done()
	if a.err != nil {
		return a.err
	}
	return fmt.Errorf("reading the store: %w", ctx.Err())
}

func (a *leftAPI) Findings(ctx context.Context, _ time.Duration, _ string, _ int) ([]server.Item, string, error) {
	return nil, "", a.wait(ctx)
}

func (a *leftAPI) Finding(ctx context.Context, _ string) (server.Detail, error) {
	return server.Detail{}, a.wait(ctx)
}

func (a *leftAPI) Rules(ctx context.Context) (any, error) { return nil, a.wait(ctx) }

// TestClientLeft: a request whose client goes away before the answer, such as a page left while it loads, counts as
// 499 and its span is no error; one that failed on its own is a 500 and an error, whether anyone waits for it or not.
func TestClientLeft(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code string
		span codes.Code
	}{
		{"the client left", nil, "499", codes.Unset},
		{"the store failed too", errors.New("the database is gone"), "500", codes.Error},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := tracingtest.Record(t)
			reg := prometheus.NewRegistry()
			api := &leftAPI{fakeAPI: &fakeAPI{}, reading: make(chan struct{}), err: tc.err}
			s, err := server.New(config.Server{Listen: "127.0.0.1:0"}, reg, func() error { return nil }, func() any { return nil }, api, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Start(t.Context()); err != nil {
				t.Fatal(err)
			}
			routes := []string{"/api/findings", "/api/findings/{id}", "/api/rules"}
			for _, route := range routes {
				ctx, leave := context.WithCancel(t.Context())
				req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+s.Addr()+strings.Replace(route, "{id}", "c@1", 1), nil)
				go func() {
					<-api.reading
					leave()
				}()
				if resp, err := http.DefaultClient.Do(req); err == nil {
					_ = resp.Body.Close()
					t.Errorf("%s answered %d before its client left", route, resp.StatusCode)
				}
				leave()
			}
			// A shutdown waits for the requests under way, so each is counted and its span has ended.
			if err := s.Shutdown(t.Context()); err != nil {
				t.Fatal(err)
			}
			want := map[string]float64{}
			for _, route := range routes {
				want[tc.code+" "+route] = 1
			}
			if got := requestCounts(t, reg); !maps.Equal(got, want) {
				t.Errorf("detective_http_requests_total = %v, want %v", got, want)
			}
			ended := rec.Ended()
			if len(ended) != len(routes) {
				t.Fatalf("%d spans, want one a request", len(ended))
			}
			for _, sp := range ended {
				if sp.Status().Code != tc.span || tracingtest.Attr(sp, "http.response.status_code") != tc.code {
					t.Errorf("%s: span status %v, attributes %v", sp.Name(), sp.Status(), sp.Attributes())
				}
			}
		})
	}
}

// requestCounts is detective_http_requests_total by code and route, such as "200 /healthz".
func requestCounts(t *testing.T, reg *prometheus.Registry) map[string]float64 {
	t.Helper()
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]float64{}
	for _, mf := range mfs {
		if mf.GetName() == "detective_http_requests_total" {
			for _, m := range mf.GetMetric() {
				var ls []string // sorted by name: code, route
				for _, l := range m.GetLabel() {
					ls = append(ls, l.GetValue())
				}
				counts[strings.Join(ls, " ")] = m.GetCounter().GetValue()
			}
		}
	}
	return counts
}

// TestStream: the live displays' stream sends events as they come, behind the API's auth, with the headers that keep
// a reverse proxy from holding them back; an error before the first event answers with its status; at most 32 are
// open at once; a shutdown ends the streams rather than waiting for them.
func TestStream(t *testing.T) {
	cfg := config.Server{Listen: "127.0.0.1:0", Auth: &config.ServerAuth{BearerTokenFile: testutil.WriteFile(t, t.TempDir(), "token", []byte("s3cret\n"))}}
	api := &fakeAPI{}
	reg := prometheus.NewRegistry()
	s, err := server.New(cfg, reg, func() error { return nil }, func() any { return nil }, api, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	url := "http://" + s.Addr() + "/api/metricml/stream"
	c := &http.Client{}
	if r := send(t, c, "GET", url, "", "", nil); r.StatusCode != http.StatusUnauthorized {
		t.Errorf("without the token: %d", r.StatusCode)
	}
	if r := send(t, c, "GET", url+"?layout=x", "s3cret", "", nil); r.StatusCode != http.StatusBadRequest {
		t.Errorf("a bad layout: %d", r.StatusCode)
	}
	if r := send(t, c, "GET", url+"?group=a.b", "s3cret", "", nil); r.StatusCode != http.StatusBadRequest {
		t.Errorf("a bad group: %d", r.StatusCode)
	}
	api.streamErr = fmt.Errorf("%w: warming", server.ErrUnavailable)
	if r := send(t, c, "GET", url, "s3cret", "", nil); r.StatusCode != http.StatusNotImplemented || strings.Contains(r.Header.Get("Content-Type"), "event-stream") {
		t.Errorf("an error before streaming: %d %s", r.StatusCode, r.Header.Get("Content-Type"))
	}
	api.streamErr = nil

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url+"?layout=3&pin_key=k&pin_layout=2&pixel=7&group=host&only=a", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer s3cret")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.Header.Get("Content-Type") != "text/event-stream" || resp.Header.Get("X-Accel-Buffering") != "no" || resp.Header.Get("Cache-Control") != "no-cache" {
		t.Errorf("headers %v", resp.Header)
	}
	rd := bufio.NewReader(resp.Body)
	var event []string
	for {
		line, err := rd.ReadString('\n')
		if err != nil {
			t.Fatalf("reading the first event: %v", err)
		}
		if line == "\n" {
			break
		}
		event = append(event, strings.TrimSpace(line))
	}
	if len(event) != 2 || event[0] != "event: wall" || event[1] != `data: {"display":"host|a","layout":3,"pin_key":"k","pin_layout":2,"pixel":7}` {
		t.Errorf("the first event: %q", event)
	}
	if open := streamsOpen(t, reg); open != 1 {
		t.Errorf("%v streams open, want 1", open)
	}
	// At most 32 streams: one more is refused, and doesn't count.
	for range 31 {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer s3cret")
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("stream %d of 32: %d", int(streamsOpen(t, reg))+1, resp.StatusCode)
		}
	}
	if r := send(t, c, "GET", url, "s3cret", "", nil); r.StatusCode != http.StatusServiceUnavailable || !strings.Contains(r.Body, "32 streams") {
		t.Errorf("the 33rd stream: %d %s, want 503", r.StatusCode, r.Body)
	}
	if open := streamsOpen(t, reg); open != 32 {
		t.Errorf("%v streams open, want 32", open)
	}
	// A shutdown ends the open streams instead of waiting for them.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown with a stream open: %v", err)
	}
	if _, err := io.ReadAll(rd); err != nil {
		t.Errorf("the stream after the shutdown: %v", err)
	}
	if open := streamsOpen(t, reg); open != 0 {
		t.Errorf("%v streams open after the shutdown, want 0", open)
	}
}

// streamsOpen reads detective_http_streams from reg.
func streamsOpen(t *testing.T, reg *prometheus.Registry) float64 {
	const name = "detective_http_streams"
	t.Helper()
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() == name {
			return mf.GetMetric()[0].GetGauge().GetValue()
		}
	}
	t.Fatalf("no %s", name)
	return 0
}

// rawPush opens a connection to addr and sends a push's headers, declaring length bytes, and sent of them; it returns
// the connection's reader, for the response.
func rawPush(t *testing.T, addr string, length, sent int) *bufio.Reader {
	t.Helper()
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	head := fmt.Sprintf("POST /api/v1/write HTTP/1.1\r\nHost: 127.0.0.1\r\nContent-Encoding: snappy\r\nContent-Type: application/x-protobuf\r\nContent-Length: %d\r\n\r\n", length)
	if _, err := conn.Write(append([]byte(head), make([]byte, sent)...)); err != nil {
		t.Fatal(err)
	}
	return bufio.NewReader(conn)
}

// statusOf reads the response to a raw request.
func statusOf(t *testing.T, rd *bufio.Reader) int {
	t.Helper()
	resp, err := http.ReadResponse(rd, nil)
	if err != nil {
		t.Fatalf("reading the response: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode
}

// TestPushBodies: a push declaring a body over the limit is refused before it's read; a body that doesn't come whole
// within its time is answered 408; at most 8 bodies are read and held at once, and a push waiting longer than its
// turn allows gets a 503, which Prometheus sends again, while the others go on.
func TestPushBodies(t *testing.T) {
	server.SetBodyTimes(t, 500*time.Millisecond, 100*time.Millisecond)
	s, err := server.New(config.Server{Listen: "127.0.0.1:0"}, prometheus.NewRegistry(), func() error { return nil }, func() any { return nil }, &fakeAPI{metricml: true}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Shutdown(context.Background()) })

	if rd := rawPush(t, s.Addr(), 11<<20, 0); statusOf(t, rd) != http.StatusRequestEntityTooLarge {
		t.Error("a body declared over 10 MB: want 413 before it's sent")
	}
	started := time.Now()
	if rd := rawPush(t, s.Addr(), 100, 10); statusOf(t, rd) != http.StatusRequestTimeout || time.Since(started) > 5*time.Second {
		t.Errorf("a body that stops: want 408 after its time, got it after %s", time.Since(started))
	}

	// Eight slow bodies hold every turn; a ninth push waits its while and gets a 503.
	var slow []*bufio.Reader
	for range 8 {
		slow = append(slow, rawPush(t, s.Addr(), 100, 10))
	}
	time.Sleep(50 * time.Millisecond) // the eight have taken their turns
	if rd := rawPush(t, s.Addr(), 10, 10); statusOf(t, rd) != http.StatusServiceUnavailable {
		t.Error("a ninth push while eight are read: want 503")
	}
	for _, rd := range slow {
		if got := statusOf(t, rd); got != http.StatusRequestTimeout {
			t.Errorf("a slow body: %d, want 408", got)
		}
	}
	if rd := rawPush(t, s.Addr(), 10, 10); statusOf(t, rd) != http.StatusNoContent {
		t.Error("a push once the slow ones are gone: want 204")
	}
}
