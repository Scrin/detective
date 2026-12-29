// Package server is Detective's own HTTP server: /healthz for container health checks, /metrics for Prometheus, /api
// for status, findings and feedback, and, when it's turned on, the web UI on every other path. It can serve TLS,
// require client certificates and require Basic or Bearer auth, so it needs no reverse proxy to be safe.
package server

import (
	"bytes"
	"context"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/links"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/tracing"
)

// API is what /api serves: findings, what's behind them, feedback on them, the settings the web UI needs, and the
// logging levels.
type API interface {
	// Findings returns a page of the findings that started within since, newest first: at most limit, after the
	// cursor the page before gave ("" for the first), and the cursor of the next page, "" after the last.
	Findings(ctx context.Context, since time.Duration, after string, limit int) (items []Item, next string, err error)
	// Finding returns a finding by its ID or short ID, with what's behind it.
	Finding(ctx context.Context, id string) (Detail, error)
	// Feedback records feedback; via says where it came from, such as the web UI, for the log.
	Feedback(ctx context.Context, id, feedback, note, via string) error
	// Candidates returns the candidates that started within since, newest first, each with its finding if it has
	// one.
	Candidates(ctx context.Context, since time.Duration) ([]CandidateItem, error)
	// Candidate returns a candidate by its ID or short ID, with its finding and links.
	Candidate(ctx context.Context, id string) (CandidateDetail, error)
	// Overview returns what Detective found over a period, and how well it judged it.
	Overview(ctx context.Context, q OverviewQuery) (any, error)
	// StoreInfo returns what the store holds, and what each signal took part in lately.
	StoreInfo(ctx context.Context) (any, error)
	// Rules returns the suppression rules with what each held back lately, and the rules feedback suggests.
	Rules(ctx context.Context) (any, error)
	Settings(ctx context.Context) any
	LogLevels() (LogState, error)
	// SetLogLevels changes the logging levels for a while; ResetLogLevels reverts them to the configured ones.
	SetLogLevels(l LogLevels, via string) (LogState, error)
	ResetLogLevels(via string) (LogState, error)
	// MetricMLWall returns the learned models' LED wall: a frame of every series, and the layout when the caller's
	// version isn't the current one. MetricMLJury returns one series' models at work: the one pinned, or one autopilot
	// picks. Both are ErrUnavailable where the models don't run.
	// Both, and MetricMLPixel and MetricMLStream, are of a display: how the viewer lays the wall out.
	MetricMLWall(display WallDisplay, version int) (any, error)
	MetricMLJury(display WallDisplay, pin JuryPin) (any, error)
	// MetricMLPixel returns the series at a pixel of the wall's layout version, for its hover card: ErrNotFound when
	// the wall has been laid out again since.
	MetricMLPixel(display WallDisplay, version, pixel int) (any, error)
	// RemoteWrite takes a remote_write request's body, snappy-compressed protobuf, for the learned models: ErrNotFound
	// when they don't take pushes, ErrInvalid for a body that isn't one, ErrTooLarge and ErrBusy.
	RemoteWrite(ctx context.Context, body []byte) error
	// ReceiveAlerts takes an Alertmanager webhook notification's body, JSON, for the alerts' investigation:
	// ErrNotFound when alerts are off, ErrInvalid for a body that isn't one, ErrBusy while Detective starts or when it
	// can't keep them, so Alertmanager sends the notification again.
	ReceiveAlerts(ctx context.Context, body []byte) error
	// MetricMLOverview returns the models at a glance, and MetricMLSeries one series in detail, ErrNotFound when it
	// isn't modelled; both ErrUnavailable where the models don't run.
	MetricMLOverview(ctx context.Context) (any, error)
	MetricMLSeries(ctx context.Context, key string) (any, error)
	// MetricMLStream sends the LED wall and the jury to out as the models change, until ctx is done: the wall's frame,
	// with its layout when version isn't the current one, then its changes; the jury on the series pinned, followed by
	// its key once it's known, or the one autopilot picks. An error before anything is sent answers as MetricMLWall's
	// would.
	MetricMLStream(ctx context.Context, display WallDisplay, version int, pin JuryPin, out EventWriter) error
}

// JuryPin is the series a viewer put before the jury: by its series key, which holds when new series lay the wall
// out again, or, until the viewer knows the key, by its pixel in a layout. Key is empty, and Layout and Pixel -1, when
// they aren't given.
type JuryPin struct {
	Key           string
	Layout, Pixel int
}

// WallDisplay is how a viewer lays the wall out: in groups by the values of the label GroupBy, job when it's "", one
// block when it's "-"; and the groups shown, every one when Only is nil. A series without the label is in the group
// "".
type WallDisplay struct {
	GroupBy string
	Only    []string
}

// labelRE is what a label's name may be.
var labelRE = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// maxWallOnly is the most groups a display may name in only: more than a wall offers but by job in a very large
// stack, and few enough that the displays kept, each keyed by its list, stay small.
const maxWallOnly = 1000

// maxStreams is the most event streams open at once. Each reads every series up to ten times a second; a page
// refused one polls instead, and tries the stream again later.
const maxStreams = 32

// wallDisplay reads the display from the query: group, the label, or - for none; and only, once for each group shown,
// empty for the series without the label; none for every group. False when it answered a bad one.
func wallDisplay(w http.ResponseWriter, r *http.Request) (WallDisplay, bool) {
	q := r.URL.Query()
	d := WallDisplay{GroupBy: q.Get("group")}
	if d.GroupBy != "" && d.GroupBy != "-" && !labelRE.MatchString(d.GroupBy) {
		http.Error(w, "group: want a label's name, or - for none", http.StatusBadRequest)
		return d, false
	}
	if only, ok := q["only"]; ok {
		if len(only) > maxWallOnly {
			http.Error(w, fmt.Sprintf("only: %d groups, at most %d; leave only out to show every group", len(only), maxWallOnly), http.StatusBadRequest)
			return d, false
		}
		d.Only = only
	}
	return d, true
}

// EventWriter sends a stream's events: a name, and data, written as JSON.
type EventWriter interface {
	Event(name string, data any) error
}

// OverviewQuery is the period an overview covers, and the triage prompt version it's narrowed to, if any. From, a
// date such as 2026-11-01 in the configured time zone, starts the period; otherwise Since reaches back from now;
// with neither, it's all time.
type OverviewQuery struct {
	Since  time.Duration
	From   string
	Prompt string
}

// LogLevels are logging levels by name: one for everything and some for single components.
type LogLevels struct {
	Level      string            `json:"level"`
	Components map[string]string `json:"components"`
	// For is how long a change lasts, such as 1h. Requests only.
	For string `json:"for,omitempty"`
}

// LogState is what /api/log shows: the configured levels, the ones in effect, when a change reverts, and the names
// it takes.
type LogState struct {
	Configured LogLevels `json:"configured"`
	Effective  LogLevels `json:"effective"`
	Until      time.Time `json:"until,omitzero"`
	Levels     []string  `json:"levels"`
	Components []string  `json:"components"`
	MaxFor     string    `json:"max_for"`
}

// Item is a finding as lists show it.
type Item struct {
	finding.Finding
	// ShortID is the ID people use: in the CLI, and in the web UI's URLs.
	ShortID string `json:"short_id"`
	// WouldNotify is whether the finding qualifies for Alertmanager, shadow mode and the daily cap aside.
	WouldNotify bool `json:"would_notify"`
	// Detectors and SignalNames are its candidate's signals' detectors and names, each once, for filtering a list;
	// missing in a finding's detail, and when the candidate is gone.
	Detectors   []string `json:"detectors,omitempty"`
	SignalNames []string `json:"signal_names,omitempty"`
}

// Detail is a finding with the case and candidate behind it, its earlier judgements when signals joined its
// candidate after it was first judged, earlier findings for the same problem, and links into Grafana when it's
// configured.
type Detail struct {
	Finding   Item         `json:"finding"`
	Case      any          `json:"case"`
	Candidate any          `json:"candidate,omitempty"`
	Earlier   []Item       `json:"earlier"`
	Past      []Item       `json:"past"`
	Links     *links.Links `json:"links,omitempty"`
}

// maxRemoteWrite is the largest remote_write body taken, as sent: Prometheus's batches are far smaller.
const maxRemoteWrite = 10 << 20

// maxAlertsBody is the largest webhook notification taken: a group of a thousand alerts is about a megabyte.
const maxAlertsBody = 8 << 20

// maxPushBodies is the most remote_write bodies read and held at once, each up to maxRemoteWrite: they wait there for a
// decoder, so many at once would hold gigabytes.
const maxPushBodies = 8

// pushBodyWait is how long a push waits for its turn to be read before a 503, which Prometheus sends again; bodyFor,
// how long a request may take to send its body once its headers have come, so a body sent slowly can't hold its
// connection, and a push its turn, for good. Variables for the tests.
var (
	pushBodyWait = 5 * time.Second
	bodyFor      = 30 * time.Second
)

// bodyDeadline has the request's body read within bodyFor. It's this request's, not the server's ReadTimeout, which
// would end the event streams too.
func bodyDeadline(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(bodyFor))
}

// jsonBody reads a small JSON body into v, within bodyFor.
func jsonBody(w http.ResponseWriter, r *http.Request, v any) error {
	bodyDeadline(w)
	return json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(v)
}

// Triage states of a candidate.
const (
	// TriageDone: the candidate has a finding, which may say the LLM couldn't be reached.
	TriageDone = "done"
	// TriageWaiting: it's young enough that triage may still come.
	TriageWaiting = "waiting"
	// TriageMissed: it's older than triage is tried for and has no finding, as when Detective wasn't running.
	TriageMissed = "missed"
	// TriageOff: Detective has no LLM configured.
	TriageOff = "off"
	// TriageSuppressed: a skip_triage suppression rule holds it back, so it isn't judged.
	TriageSuppressed = "suppressed"
)

// CandidateItem is a candidate as lists show it.
type CandidateItem struct {
	ID          string    `json:"id"`
	ShortID     string    `json:"short_id"`
	Fingerprint string    `json:"fingerprint"`
	Start       time.Time `json:"start"`
	End         time.Time `json:"end,omitzero"`
	LastActive  time.Time `json:"last_active"`
	Title       string    `json:"title"`
	Critical    bool      `json:"critical,omitempty"`
	// Entity holds the primary signal's entity labels.
	Entity map[string]string `json:"entity"`
	// Signals counts the signals, and Detectors names their detectors, each once, in the candidate's order.
	Signals   int      `json:"signals"`
	Detectors []string `json:"detectors"`
	// Triage is TriageDone, TriageWaiting, TriageMissed, TriageOff or TriageSuppressed; Finding is set when it's
	// done.
	Triage  string `json:"triage"`
	Finding *Item  `json:"finding,omitempty"`
	// Suppressed is the suppression rule holding it back, if any.
	Suppressed *correlate.Suppression `json:"suppressed,omitempty"`
}

// CandidateDetail is a candidate with its signals, changes and recurrence, its finding, and links into Grafana when
// it's configured.
type CandidateDetail struct {
	Candidate any    `json:"candidate"`
	ShortID   string `json:"short_id"`
	// Entity holds the primary signal's entity labels.
	Entity  map[string]string `json:"entity"`
	Triage  string            `json:"triage"`
	Finding *Item             `json:"finding,omitempty"`
	Links   *links.Links      `json:"links,omitempty"`
}

// ErrNotFound is what API returns for a finding that doesn't exist; ErrInvalid wraps a request it can't take, and
// ErrUnavailable what it can't do in this process; ErrTooLarge, a request too large to take; ErrBusy, one to send again
// later.
var (
	ErrNotFound    = errors.New("not found")
	ErrInvalid     = errors.New("invalid request")
	ErrUnavailable = errors.New("not available")
	ErrTooLarge    = errors.New("too large")
	ErrBusy        = errors.New("busy")
)

// Server serves the endpoints.
type Server struct {
	srv *http.Server
	ln  net.Listener
	cfg config.Server
	log *slog.Logger

	// refused counts requests auth turned away; wrong and strangers count those with a wrong credential, and those to
	// a host not Detective's, since the log last warned of them.
	refused  *prometheus.CounterVec
	requests *prometheus.CounterVec
	// streams shows the event streams open, which open counts against maxStreams; closing is closed when the server
	// shuts down, which ends them.
	streams prometheus.Gauge
	open    atomic.Int32
	closing chan struct{}
	// pushBodies holds a place for each push body being read, or held for a decoder.
	pushBodies chan struct{}
	mu         sync.Mutex
	wrong      burst
	strangers  burst
}

// burst counts refusals of one kind since the WARN about them, at most once a minute, last said so.
type burst struct {
	n  int
	at time.Time
}

// New returns a server for cfg. health returns nil while Detective is healthy; status returns what /api/status
// shows; api serves the rest of /api, and may be nil; ui is the web UI, nil when this build has none. log gets the
// requests at DEBUG, and may be nil. Neither /api/status nor /metrics includes log content.
func New(cfg config.Server, reg *prometheus.Registry, health func() error, status func() any, api API, ui http.Handler, log *slog.Logger) (*Server, error) {
	if cfg.WebUI && ui == nil {
		return nil, errors.New("server.web_ui: this build has no web UI; build with -tags embed, or use the image")
	}
	s := &Server{cfg: cfg, log: logging.Or(log), refused: prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "detective_auth_refused_total",
		Help: "Requests refused for their credential, by reason: no credential, wrong credential or no client certificate; or, without auth, unknown host, for a name not Detective's.",
	}, []string{"reason"})}
	reg.MustRegister(s.refused)
	// At 0 from the start: a series made at its first refusal starts at 1, which increase() doesn't see, and a single
	// unknown host is what DetectiveUnknownHost alerts on.
	for _, reason := range []string{"no credential", "wrong credential", "no client certificate", "unknown host"} {
		s.refused.WithLabelValues(reason)
	}
	// Defined before the requests' counter, which has labels, as the metrics reference's test reads a metric's labels
	// as the first list after its name.
	s.streams = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "detective_http_streams", Help: "Event streams open now: the web UI's live displays.",
	})
	reg.MustRegister(s.streams)
	s.closing = make(chan struct{})
	s.pushBodies = make(chan struct{}, maxPushBodies)
	s.requests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "detective_http_requests_total",
		Help: "Requests Detective's server answered, by route (the API's patterns; ui for the web UI's pages; unrouted for none) and code.",
	}, []string{"route", "code"})
	reg.MustRegister(s.requests)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		if err := health(); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
	// Exemplars, which link a latency to a trace, only travel in the OpenMetrics format.
	metrics := promhttp.HandlerFor(reg, promhttp.HandlerOpts{Registry: reg, EnableOpenMetrics: tracing.Enabled()})
	if cfg.AuthMetrics() {
		metrics = s.auth(metrics)
	}
	mux.Handle("GET /metrics", metrics)
	mux.Handle("GET /api/status", s.auth(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, status()) })))
	// An unknown API path is a 404, never the web UI.
	mux.Handle("GET /api/", s.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no such endpoint: "+r.URL.Path, http.StatusNotFound)
	})))
	if cfg.WebUI {
		mux.Handle("GET /", s.auth(ui))
	}
	if api != nil {
		mux.Handle("GET /api/findings", s.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			since, ok := sinceParam(w, r)
			if !ok {
				return
			}
			limit, ok := limitParam(w, r)
			if !ok {
				return
			}
			fs, next, err := api.Findings(r.Context(), since, r.URL.Query().Get("after"), limit)
			switch {
			case errors.Is(err, ErrInvalid):
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			case err != nil:
				fail(w, r, err)
				return
			}
			if next != "" {
				q := r.URL.Query()
				q.Set("after", next)
				w.Header().Set("Link", "<"+(&url.URL{Path: r.URL.Path, RawQuery: q.Encode()}).String()+`>; rel="next"`)
			}
			writeJSON(w, fs)
		})))
		mux.Handle("GET /api/candidates", s.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			since, ok := sinceParam(w, r)
			if !ok {
				return
			}
			cs, err := api.Candidates(r.Context(), since)
			if err != nil {
				fail(w, r, err)
				return
			}
			writeJSON(w, cs)
		})))
		mux.Handle("GET /api/candidates/{id}", s.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			d, err := api.Candidate(r.Context(), r.PathValue("id"))
			if !found(w, r, err, "candidate") {
				return
			}
			writeJSON(w, d)
		})))
		mux.Handle("GET /api/findings/{id}", s.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			d, err := api.Finding(r.Context(), r.PathValue("id"))
			if !found(w, r, err, "finding") {
				return
			}
			writeJSON(w, d)
		})))
		mux.Handle("GET /api/overview", s.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			q := OverviewQuery{From: r.URL.Query().Get("from"), Prompt: r.URL.Query().Get("prompt")}
			if v := r.URL.Query().Get("since"); v != "" && q.From == "" {
				d, err := time.ParseDuration(v)
				if err != nil || d <= 0 {
					http.Error(w, "since: want a positive duration such as 720h", http.StatusBadRequest)
					return
				}
				q.Since = d
			}
			o, err := api.Overview(r.Context(), q)
			if errors.Is(err, ErrInvalid) {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if err != nil {
				fail(w, r, err)
				return
			}
			writeJSON(w, o)
		})))
		mux.Handle("GET /api/store", s.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			info, err := api.StoreInfo(r.Context())
			if err != nil {
				fail(w, r, err)
				return
			}
			writeJSON(w, info)
		})))
		mux.Handle("GET /api/rules", s.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			v, err := api.Rules(r.Context())
			answer(w, r, v, err)
		})))
		mux.Handle("GET /api/metricml", s.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			v, err := api.MetricMLOverview(r.Context())
			answer(w, r, v, err)
		})))
		mux.Handle("GET /api/metricml/series", s.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := r.URL.Query().Get("key")
			if key == "" {
				http.Error(w, "key: want the series' key, as the Metric ML page links to it", http.StatusBadRequest)
				return
			}
			v, err := api.MetricMLSeries(r.Context(), key)
			answer(w, r, v, err)
		})))
		mux.Handle("GET /api/metricml/wall", s.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			version, ok := intParam(w, r, "layout")
			if !ok {
				return
			}
			display, ok := wallDisplay(w, r)
			if !ok {
				return
			}
			v, err := api.MetricMLWall(display, version)
			answer(w, r, v, err)
		})))
		mux.Handle("GET /api/metricml/pixel", s.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			pin, ok := juryPin(w, r, "", "layout")
			if !ok {
				return
			}
			if pin.Layout < 0 || pin.Pixel < 0 {
				http.Error(w, "layout and pixel: want both, as the wall's layout gave them", http.StatusBadRequest)
				return
			}
			display, ok := wallDisplay(w, r)
			if !ok {
				return
			}
			v, err := api.MetricMLPixel(display, pin.Layout, pin.Pixel)
			answer(w, r, v, err)
		})))
		mux.Handle("GET /api/metricml/jury", s.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			pin, ok := juryPin(w, r, "key", "layout")
			if !ok {
				return
			}
			display, ok := wallDisplay(w, r)
			if !ok {
				return
			}
			v, err := api.MetricMLJury(display, pin)
			answer(w, r, v, err)
		})))
		// The live displays as an event stream, until the client goes or the server shuts down. It may last hours, so it
		// gets no span; its request counts when it ends.
		mux.Handle("GET /api/metricml/stream", s.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			version, ok := intParam(w, r, "layout")
			if !ok {
				return
			}
			pin, ok := juryPin(w, r, "pin_key", "pin_layout")
			if !ok {
				return
			}
			display, ok := wallDisplay(w, r)
			if !ok {
				return
			}
			if s.open.Add(1) > maxStreams {
				s.open.Add(-1)
				http.Error(w, fmt.Sprintf("%d streams are open, the most there may be: close a live display elsewhere; this one polls meanwhile", maxStreams),
					http.StatusServiceUnavailable)
				return
			}
			defer s.open.Add(-1)
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			go func() {
				select {
				case <-s.closing:
					cancel()
				case <-ctx.Done():
				}
			}()
			s.streams.Inc()
			defer s.streams.Dec()
			ew := &eventWriter{w: w, rc: http.NewResponseController(w)}
			if err := api.MetricMLStream(ctx, display, version, pin, ew); err != nil && !ew.started {
				answer(w, r, nil, err)
			}
		})))
		// Prometheus's remote_write, 1.0: snappy-compressed protobuf. 204 when taken; 4xx it doesn't send again, 5xx it does.
		mux.Handle("POST /api/v1/write", s.pushAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Content-Encoding") != "snappy" || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-protobuf") ||
				strings.Contains(r.Header.Get("Content-Type"), "io.prometheus.write.v2") {
				http.Error(w, "want remote_write 1.0: Content-Encoding snappy, Content-Type application/x-protobuf", http.StatusUnsupportedMediaType)
				return
			}
			if r.ContentLength > maxRemoteWrite {
				http.Error(w, fmt.Sprintf("the body is %d bytes, over %d; lower max_samples_per_send in Prometheus's queue_config", r.ContentLength, maxRemoteWrite),
					http.StatusRequestEntityTooLarge)
				return
			}
			wait := time.NewTimer(pushBodyWait)
			defer wait.Stop()
			select {
			case s.pushBodies <- struct{}{}:
				defer func() { <-s.pushBodies }()
			case <-wait.C:
				http.Error(w, fmt.Sprintf("%d pushes are being read; Prometheus sends it again", maxPushBodies), http.StatusServiceUnavailable)
				return
			case <-r.Context().Done():
				return
			}
			bodyDeadline(w)
			// Sized from Content-Length, which Prometheus sends, so reading doesn't grow the buffer to twice the body.
			buf := bytes.NewBuffer(make([]byte, 0, int(max(r.ContentLength, 0))+bytes.MinRead)) //nolint:gosec // at most maxRemoteWrite, checked above
			if _, err := buf.ReadFrom(http.MaxBytesReader(w, r.Body, maxRemoteWrite)); err != nil {
				if tooBig := (*http.MaxBytesError)(nil); errors.As(err, &tooBig) {
					http.Error(w, fmt.Sprintf("the body is over %d bytes; lower max_samples_per_send in Prometheus's queue_config", maxRemoteWrite),
						http.StatusRequestEntityTooLarge)
					return
				}
				http.Error(w, fmt.Sprintf("the body didn't come whole within %s: %v", bodyFor, err), http.StatusRequestTimeout)
				return
			}
			body := buf.Bytes()
			if err := api.RemoteWrite(r.Context(), body); err != nil {
				answer(w, r, nil, err)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		})))
		// Alertmanager's webhook: a notification of firing and resolved alerts, for the alerts' investigation. 204 when
		// taken; Alertmanager sends again on a 5xx, not on a 4xx.
		mux.Handle("POST /api/alertmanager", s.alertsAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
				http.Error(w, "want JSON: an Alertmanager webhook_config, or Grafana alerting's webhook contact point", http.StatusUnsupportedMediaType)
				return
			}
			bodyDeadline(w)
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxAlertsBody))
			if err != nil {
				if tooBig := (*http.MaxBytesError)(nil); errors.As(err, &tooBig) {
					http.Error(w, fmt.Sprintf("the notification is over %d bytes; set max_alerts in the receiver's webhook_config", maxAlertsBody),
						http.StatusRequestEntityTooLarge)
					return
				}
				http.Error(w, fmt.Sprintf("the body didn't come whole within %s: %v", bodyFor, err), http.StatusRequestTimeout)
				return
			}
			if err := api.ReceiveAlerts(r.Context(), body); err != nil {
				answer(w, r, nil, err)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		})))
		mux.Handle("GET /api/settings", s.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, api.Settings(r.Context()))
		})))
		mux.Handle("POST /api/findings/{id}/feedback", s.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !sameSiteJSON(w, r, "feedback") {
				return
			}
			var body struct {
				Feedback string `json:"feedback"`
				Note     string `json:"note"`
			}
			if err := jsonBody(w, r, &body); err != nil || !slices.Contains(finding.Feedbacks, body.Feedback) {
				http.Error(w, `want {"feedback": "`+strings.Join(finding.Feedbacks, `" | "`)+`", "note": "…"}`, http.StatusBadRequest)
				return
			}
			trace.SpanFromContext(r.Context()).SetAttributes(tracing.Finding.String(r.PathValue("id")), tracing.Feedback.String(body.Feedback),
				tracing.Via.String(via(r)))
			if !found(w, r, api.Feedback(r.Context(), r.PathValue("id"), body.Feedback, body.Note, via(r)), "finding") {
				return
			}
			w.WriteHeader(http.StatusNoContent)
		})))
		mux.Handle("GET /api/log", s.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			st, err := api.LogLevels()
			answer(w, r, st, err)
		})))
		mux.Handle("PUT /api/log", s.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !sameSiteJSON(w, r, "a change of log levels") {
				return
			}
			var body LogLevels
			if err := jsonBody(w, r, &body); err != nil {
				http.Error(w, `want {"level": "debug", "components": {"llm": "trace"}, "for": "1h"}`, http.StatusBadRequest)
				return
			}
			trace.SpanFromContext(r.Context()).SetAttributes(attribute.String("detective.log.level", body.Level),
				attribute.String("detective.log.for", body.For), tracing.Via.String(via(r)))
			st, err := api.SetLogLevels(body, via(r))
			answer(w, r, st, err)
		})))
		mux.Handle("DELETE /api/log", s.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
				http.Error(w, "a change of log levels can't come from another site", http.StatusForbidden)
				return
			}
			st, err := api.ResetLogLevels(via(r))
			answer(w, r, st, err)
		})))
	}
	// No ReadTimeout or WriteTimeout, which would end the event streams: bodies have a deadline of their own (bodyFor);
	// an idle connection is closed after two minutes.
	s.srv = &http.Server{
		Addr: cfg.Listen, Handler: headers(traced(s.logRequests(s.hosts(mux)))), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute,
	}
	if cfg.TLS != nil {
		tc, err := tlsConfig(cfg.TLS, s.log)
		if err != nil {
			return nil, err
		}
		s.srv.TLSConfig = tc
	}
	return s, nil
}

// sameSiteJSON refuses a request a page on another site could send with a browser's credentials, and says so. A
// cross-site page can't send JSON without a CORS preflight, which this server never answers, and browsers say
// where a request comes from. what names the request in the refusal.
func sameSiteJSON(w http.ResponseWriter, r *http.Request, what string) bool {
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		http.Error(w, what+" can't come from another site", http.StatusForbidden)
		return false
	}
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		http.Error(w, "send "+what+" as Content-Type: application/json", http.StatusUnsupportedMediaType)
		return false
	}
	return true
}

// via says where a request that changes something came from, for the log: the web UI marks its own.
func via(r *http.Request) string {
	if r.Header.Get("X-Detective-Client") == "web-ui" {
		return "web UI"
	}
	return "API"
}

// statusClientLeft is the status nginx gives a request whose client went away before its answer. HTTP has none for it.
const statusClientLeft = 499

// fail answers with err and 500. A request cut short because its client went away, such as a page left while it loads,
// is a statusClientLeft instead: nobody reads the answer, and a 500 would count it, and trace it, as a failure here.
func fail(w http.ResponseWriter, r *http.Request, err error) {
	status := http.StatusInternalServerError
	if errors.Is(err, context.Canceled) && r.Context().Err() != nil {
		status = statusClientLeft
	}
	http.Error(w, err.Error(), status)
}

// answer writes v as JSON, or err as the status it means.
func answer(w http.ResponseWriter, r *http.Request, v any, err error) {
	switch {
	case errors.Is(err, ErrNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, ErrInvalid):
		http.Error(w, err.Error(), http.StatusBadRequest)
	case errors.Is(err, ErrUnavailable):
		http.Error(w, err.Error(), http.StatusNotImplemented)
	case errors.Is(err, ErrTooLarge):
		http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
	case errors.Is(err, ErrBusy):
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
	case err != nil:
		fail(w, r, err)
	default:
		writeJSON(w, v)
	}
}

// logRequests logs each request at DEBUG, or TRACE for health checks and scrapes, which come every few seconds.
func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		level := logging.LevelDebug
		if r.URL.Path == "/healthz" || r.URL.Path == "/metrics" {
			level = logging.LevelTrace
		}
		started := time.Now()
		rec := &recorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		// The router has written the pattern it matched into r.
		s.requests.WithLabelValues(route(r.Pattern), strconv.Itoa(rec.status)).Inc()
		if !s.log.Enabled(r.Context(), level) {
			return
		}
		attrs := []any{
			"method", r.Method, "path", r.URL.Path, "status", rec.status, "duration", time.Since(started), "bytes", rec.bytes,
			"remote", r.RemoteAddr, "user_agent", r.UserAgent(),
		}
		if f := r.Header.Get("X-Forwarded-For"); f != "" {
			attrs = append(attrs, "forwarded_for", f)
		}
		s.log.Log(r.Context(), level, "request", attrs...)
	})
}

// traced makes a SERVER span of each request but health checks and scrapes, continuing the trace a reverse proxy
// in front started. The span is named by the route the request matched, such as GET /api/findings/{id}.
func traced(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || r.URL.Path == "/metrics" || r.URL.Path == "/api/metricml/stream" {
			next.ServeHTTP(w, r)
			return
		}
		ctx := tracing.Extract(r.Context(), propagation.HeaderCarrier(r.Header))
		ctx, span := tracing.Start(ctx, r.Method, trace.WithSpanKind(trace.SpanKindServer))
		defer span.End()
		if !span.IsRecording() {
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		span.SetAttributes(
			tracing.HTTPMethod.String(r.Method), tracing.URLPath.String(r.URL.Path), tracing.URLScheme.String(scheme(r)),
			tracing.ClientAddress.String(clientAddress(r)), tracing.UserAgent.String(r.UserAgent()),
			tracing.ProtocolVer.String(fmt.Sprintf("%d.%d", r.ProtoMajor, r.ProtoMinor)),
		)
		rec := &recorder{ResponseWriter: w, status: http.StatusOK}
		rr := r.WithContext(ctx)
		next.ServeHTTP(rec, rr)
		// The mux names the route it matched on the request it was given.
		if route := strings.TrimPrefix(rr.Pattern, r.Method+" "); route != "" {
			span.SetName(r.Method + " " + route)
			span.SetAttributes(tracing.HTTPRoute.String(route))
		}
		span.SetAttributes(tracing.HTTPStatus.Int(rec.status))
		if rec.status >= 500 {
			span.SetAttributes(tracing.ErrorType.String(strconv.Itoa(rec.status)))
			span.SetStatus(codes.Error, http.StatusText(rec.status))
		}
	})
}

func scheme(r *http.Request) string {
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

// clientAddress is the first address in X-Forwarded-For, which a reverse proxy sets, or the peer's.
func clientAddress(r *http.Request) string {
	if f := r.Header.Get("X-Forwarded-For"); f != "" {
		first, _, _ := strings.Cut(f, ",")
		return strings.TrimSpace(first)
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// recorder notes a response's status and size for the log.
type recorder struct {
	http.ResponseWriter
	status, bytes int
}

func (r *recorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(b []byte) (int, error) {
	n, err := r.ResponseWriter.Write(b)
	r.bytes += n
	return n, err
}

// Unwrap gives http.ResponseController the writer underneath, so an event stream can flush through.
func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// eventWriter writes Server-Sent Events, each flushed at once. Its headers go with the first event, so an error
// before it can still answer with a status.
type eventWriter struct {
	w       http.ResponseWriter
	rc      *http.ResponseController
	started bool
}

// Event writes one event, its data as JSON.
func (e *eventWriter) Event(name string, data any) error {
	b, err := json.Marshal(data)
	if err != nil {
		return err
	}
	if !e.started {
		h := e.w.Header()
		h.Set("Content-Type", "text/event-stream")
		h.Set("Cache-Control", "no-cache")
		// nginx buffers a proxied response unless told not to, which would hold the events back.
		h.Set("X-Accel-Buffering", "no")
		e.w.WriteHeader(http.StatusOK)
		e.started = true
	}
	if _, err := fmt.Fprintf(e.w, "event: %s\ndata: %s\n\n", name, b); err != nil {
		return err
	}
	return e.rc.Flush()
}

// headers sets the headers every response gets: no MIME sniffing, and no Referer to other sites.
func headers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

// found answers a failed lookup of what, such as a finding: 404 when there's none, 500 when it failed.
func found(w http.ResponseWriter, r *http.Request, err error, what string) bool {
	switch {
	case errors.Is(err, ErrNotFound):
		http.Error(w, "no such "+what, http.StatusNotFound)
		return false
	case err != nil:
		fail(w, r, err)
		return false
	}
	return true
}

// sinceParam is the request's since, such as 24h; 7 days without one. It answers a bad one with 400.
func sinceParam(w http.ResponseWriter, r *http.Request) (time.Duration, bool) {
	v := r.URL.Query().Get("since")
	if v == "" {
		return 7 * 24 * time.Hour, true
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		http.Error(w, "since: want a positive duration such as 24h", http.StatusBadRequest)
		return 0, false
	}
	return d, true
}

// limitParam is the request's limit, how many rows a page may hold at most; 0 without one, which leaves it to the
// API. It answers a bad one with 400.
func limitParam(w http.ResponseWriter, r *http.Request) (int, bool) {
	v := r.URL.Query().Get("limit")
	if v == "" {
		return 0, true
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		http.Error(w, "limit: want a positive number of rows", http.StatusBadRequest)
		return 0, false
	}
	return n, true
}

// intParam reads the query parameter name as a whole number; -1 when it's missing.
// juryPin reads the jury's pin from the query: the series key, and the layout and pixel, under the names given for
// the first two; false when it answered a bad one.
func juryPin(w http.ResponseWriter, r *http.Request, key, layout string) (JuryPin, bool) {
	pin := JuryPin{Key: r.URL.Query().Get(key)}
	var ok bool
	if pin.Layout, ok = intParam(w, r, layout); !ok {
		return pin, false
	}
	pin.Pixel, ok = intParam(w, r, "pixel")
	return pin, ok
}

func intParam(w http.ResponseWriter, r *http.Request, name string) (int, bool) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return -1, true
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		http.Error(w, name+": want a whole number, as the last answer gave it", http.StatusBadRequest)
		return 0, false
	}
	return n, true
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

// auth requires a verified client certificate when the server names a CA for them, and server.auth's credential
// when there is one. With neither, it lets everything through.
func (s *Server) auth(next http.Handler) http.Handler { return s.guard(next, s.cfg.Auth) }

// pushAuth guards remote_write's pushes as auth does, but takes server.push_auth's credential too, which nothing
// else takes; with push_auth and no auth, only push_auth's.
func (s *Server) pushAuth(next http.Handler) http.Handler {
	return s.guard(next, s.cfg.PushAuth, s.cfg.Auth)
}

// alertsAuth guards Alertmanager's webhook as auth does, but takes server.alerts_auth's credential too, which nothing
// else takes; with alerts_auth and no auth, only alerts_auth's.
func (s *Server) alertsAuth(next http.Handler) http.Handler {
	return s.guard(next, s.cfg.AlertsAuth, s.cfg.Auth)
}

// guard requires a verified client certificate when the server names a CA for them, and any one of creds, those not
// nil, when there are some. With neither, it lets everything through.
func (s *Server) guard(next http.Handler, creds ...*config.ServerAuth) http.Handler {
	creds = slices.DeleteFunc(creds, func(a *config.ServerAuth) bool { return a == nil })
	certs := s.cfg.TLS != nil && s.cfg.TLS.ClientCAFile != ""
	if len(creds) == 0 && !certs {
		return next
	}
	basic := slices.ContainsFunc(creds, func(a *config.ServerAuth) bool { return a.BasicAuth != nil })
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if certs && (r.TLS == nil || len(r.TLS.VerifiedChains) == 0) {
			s.refuse(r, "no client certificate")
			http.Error(w, "a client certificate is required", http.StatusUnauthorized)
			return
		}
		if len(creds) == 0 {
			next.ServeHTTP(w, r)
			return
		}
		if basic {
			w.Header().Set("WWW-Authenticate", `Basic realm="detective"`)
		}
		var errs []error
		for _, a := range creds {
			ok, err := carries(r, a)
			if ok {
				next.ServeHTTP(w, r)
				return
			}
			if err != nil {
				errs = append(errs, err)
			}
		}
		if len(errs) > 0 {
			s.log.Error("server auth: can't read the credential", "err", errors.Join(errs...))
			http.Error(w, "the server can't read its credential", http.StatusInternalServerError)
			return
		}
		reason := "no credential"
		if r.Header.Get("Authorization") != "" {
			reason = "wrong credential"
		}
		s.refuse(r, reason)
		http.Error(w, "unauthorised", http.StatusUnauthorized)
	})
}

// carries reports whether r carries a's credential. err is a's file that can't be read.
func carries(r *http.Request, a *config.ServerAuth) (bool, error) {
	if a.BasicAuth != nil {
		user, pass, given := r.BasicAuth()
		want, err := secret(a.BasicAuth.PasswordFile)
		return given && equal(user, a.BasicAuth.Username) && equal(pass, want), err
	}
	token, given := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	want, err := secret(a.BearerTokenFile)
	return given && equal(token, want), err
}

// refuse counts and logs a request turned away for its credential or its host. A request without a credential is how
// a browser learns to prompt, so only wrong credentials and unknown hosts are a WARN: at most once a minute each,
// with how many came since.
func (s *Server) refuse(r *http.Request, reason string) {
	s.refused.WithLabelValues(reason).Inc()
	s.log.Debug("auth refused", "path", r.URL.Path, "remote", r.RemoteAddr, "reason", reason)
	b, event := &s.wrong, "wrong credentials"
	attrs := []any{"last_remote", r.RemoteAddr, "last_path", r.URL.Path}
	switch reason {
	case "wrong credential":
	case "unknown host":
		b, event = &s.strangers, "unknown hosts"
		attrs = append(attrs, "last_host", shortHost(r.Host))
	default:
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b.n++
	if now := time.Now(); now.Sub(b.at) >= time.Minute {
		s.log.Warn(event, append([]any{"refused", b.n}, attrs...)...)
		b.n, b.at = 0, now
	}
}

// localSuffixes are domains no one can register in public DNS, so a page on the internet can't point a name in them
// at Detective.
var localSuffixes = []string{".localhost", ".local", ".internal", ".home.arpa", ".lan", ".svc"}

// hostCheck tells Detective's own names from others, for a server without auth: IP addresses, names without a dot or
// under localSuffixes, external_url's and listen's host, and allowed_hosts. It's nil when every name is answered: with
// auth, or allowed_hosts "*".
func hostCheck(cfg config.Server) func(host string) bool {
	if cfg.Auth != nil || slices.Contains(cfg.AllowedHosts, "*") {
		return nil
	}
	names := map[string]bool{}
	for _, h := range cfg.AllowedHosts {
		names[normalHost(h)] = true
	}
	if u, err := url.Parse(cfg.ExternalURL); err == nil && u.Hostname() != "" {
		names[normalHost(u.Hostname())] = true
	}
	if h, _, err := net.SplitHostPort(cfg.Listen); err == nil && h != "" {
		names[normalHost(h)] = true
	}
	return func(host string) bool {
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		host = normalHost(host)
		if !strings.Contains(host, ".") || net.ParseIP(host) != nil || names[host] {
			return true
		}
		for _, s := range localSuffixes {
			if strings.HasSuffix(host, s) {
				return true
			}
		}
		return false
	}
}

// normalHost is a host as hostCheck compares it: in lower case, without an IPv6 address's brackets or a final dot.
func normalHost(h string) string {
	return strings.TrimSuffix(strings.Trim(strings.ToLower(h), "[]"), ".")
}

// shortHost is a request's host as the log and an error show it: the Host header is the client's to choose.
func shortHost(h string) string {
	if len(h) > 255 {
		return h[:255] + "…"
	}
	return h
}

// hosts refuses a request addressed to a name that isn't Detective's, without auth. A web page can point a name of its
// own at Detective's address after loading (DNS rebinding); its script then reads and writes Detective's API through
// the browser of whoever opened it, as the same origin, but every request still names the page's host.
func (s *Server) hosts(next http.Handler) http.Handler {
	ours := hostCheck(s.cfg)
	if ours == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ours(r.Host) {
			s.refuse(r, "unknown host")
			http.Error(w, fmt.Sprintf("Detective doesn't answer to the host %q: without server.auth, it answers only its own names, "+
				"so a web page can't reach it through someone's browser. Add the name to server.allowed_hosts, or set server.auth", shortHost(r.Host)),
				http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// secret reads a credential file, so rotating it needs no restart.
func secret(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return "", fmt.Errorf("%s is empty", path)
	}
	return s, nil
}

func equal(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

// tlsConfig serves the certificate in t, read again when its files change, and requires client certificates when
// t names a CA for them. log gets each reload.
func tlsConfig(t *config.ServerTLS, log *slog.Logger) (*tls.Config, error) {
	kp := &keyPair{cert: t.CertFile, key: t.KeyFile, log: log}
	if _, err := kp.get(nil); err != nil {
		return nil, fmt.Errorf("server.tls: %w", err)
	}
	tc := &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: kp.get}
	if t.ClientCAFile != "" {
		pem, err := os.ReadFile(t.ClientCAFile)
		if err != nil {
			return nil, fmt.Errorf("server.tls.client_ca_file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("server.tls.client_ca_file: %s has no PEM certificate", t.ClientCAFile)
		}
		// Verified when given; required by auth on everything but /healthz, which container health checks reach
		// without one.
		tc.ClientCAs, tc.ClientAuth = pool, tls.VerifyClientCertIfGiven
	}
	return tc, nil
}

// keyPair loads a certificate and key, again when either file changes.
type keyPair struct {
	cert, key string
	log       *slog.Logger
	mu        sync.Mutex
	loaded    *tls.Certificate
	stamp     string
}

func (k *keyPair) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	stamp := ""
	for _, p := range []string{k.cert, k.key} {
		fi, err := os.Stat(p)
		if err != nil {
			return nil, err
		}
		stamp += fi.ModTime().String() + fmt.Sprint(fi.Size())
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.loaded != nil && stamp == k.stamp {
		return k.loaded, nil
	}
	c, err := tls.LoadX509KeyPair(k.cert, k.key)
	if err != nil {
		return nil, err
	}
	if k.loaded != nil && c.Leaf != nil {
		k.log.Info("TLS certificate reloaded", "cert_file", k.cert, "expires", c.Leaf.NotAfter.UTC())
	}
	k.loaded, k.stamp = &c, stamp
	return k.loaded, nil
}

// Start listens and serves in the background.
func (s *Server) Start(ctx context.Context) error {
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", s.srv.Addr)
	if err != nil {
		return err
	}
	s.ln = ln
	if s.srv.TLSConfig != nil {
		ln = tls.NewListener(ln, s.srv.TLSConfig)
	}
	s.srv.RegisterOnShutdown(func() { close(s.closing) })
	go func() {
		if err := s.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.log.Error("HTTP server stopped", "err", err)
		}
	}()
	return nil
}

// Addr returns the address the server listens on.
func (s *Server) Addr() string { return s.ln.Addr().String() }

// Shutdown stops the server, waiting for requests in flight.
func (s *Server) Shutdown(ctx context.Context) error { return s.srv.Shutdown(ctx) }

// route names a request's route for metrics: the pattern the router matched, without its method; ui for the web
// UI's pages, which are every other path; unrouted when nothing matched.
func route(pattern string) string {
	_, path, ok := strings.Cut(pattern, " ")
	if !ok {
		path = pattern
	}
	switch path {
	case "":
		return "unrouted"
	case "/":
		return "ui"
	}
	return path
}
