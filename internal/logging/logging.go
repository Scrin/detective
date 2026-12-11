// Package logging decides what Detective logs and how it's written: seven levels from TRACE to CRITICAL, a level per
// component, and levels changed at runtime that revert by themselves. Everything logs through log/slog; components
// get a logger with their name in the "component" attribute.
package logging

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/Scrin/detective/internal/clock"
)

// The levels, at slog's distances. TRACE, NOTICE and CRITICAL are Detective's additions.
const (
	LevelTrace    = slog.Level(-8)
	LevelDebug    = slog.LevelDebug
	LevelInfo     = slog.LevelInfo
	LevelNotice   = slog.Level(2)
	LevelWarn     = slog.LevelWarn
	LevelError    = slog.LevelError
	LevelCritical = slog.Level(12)
)

var levels = []slog.Level{LevelTrace, LevelDebug, LevelInfo, LevelNotice, LevelWarn, LevelError, LevelCritical}

// Names are the levels' names, lowest first, as the config and the API take them.
var Names = []string{"trace", "debug", "info", "notice", "warn", "error", "critical"}

// ParseLevel returns the level named s, in any case.
func ParseLevel(s string) (slog.Level, error) {
	if i := slices.Index(Names, strings.ToLower(strings.TrimSpace(s))); i >= 0 {
		return levels[i], nil
	}
	return 0, fmt.Errorf("unknown log level %q (want %s)", s, strings.Join(Names, ", "))
}

// Name returns a level's name in capitals, as log lines carry it.
func Name(l slog.Level) string {
	if i := slices.Index(levels, l); i >= 0 {
		return strings.ToUpper(Names[i])
	}
	return l.String()
}

// The components: the parts of Detective that log under their own name, each with its own level.
const (
	Runner    = "runner"
	Detect    = "detect"
	Intake    = "intake"
	Correlate = "correlate"
	Triage    = "triage"
	Classify  = "classify"
	LLM       = "llm"
	Query     = "query"
	Notify    = "notify"
	Annotate  = "annotate"
	Server    = "server"
	Store     = "store"
	Tracing   = "tracing"
	MetricML  = "metricml"
	Alerts    = "alerts"
)

// Components lists every component.
var Components = []string{Runner, Detect, Intake, Correlate, Triage, Classify, LLM, Query, Notify, Annotate, Server, Store, Tracing, MetricML, Alerts}

// Levels is a level for everything, and levels for single components that override it.
type Levels struct {
	Level      slog.Level
	Components map[string]slog.Level
}

// ParseLevels reads a level and per-component levels by name.
func ParseLevels(level string, components map[string]string) (Levels, error) {
	l, err := ParseLevel(level)
	if err != nil {
		return Levels{}, err
	}
	out := Levels{Level: l, Components: map[string]slog.Level{}}
	for _, name := range slices.Sorted(maps.Keys(components)) {
		if !slices.Contains(Components, name) {
			return Levels{}, fmt.Errorf("unknown component %q (want one of %s)", name, strings.Join(Components, ", "))
		}
		cl, err := ParseLevel(components[name])
		if err != nil {
			return Levels{}, fmt.Errorf("%s: %w", name, err)
		}
		out.Components[name] = cl
	}
	return out, nil
}

// For returns the level a component logs at.
func (l Levels) For(component string) slog.Level {
	if cl, ok := l.Components[component]; ok {
		return cl
	}
	return l.Level
}

// Names returns the levels by name, for the API and log lines.
func (l Levels) Names() (string, map[string]string) {
	components := map[string]string{}
	for k, v := range l.Components {
		components[k] = strings.ToLower(Name(v))
	}
	return strings.ToLower(Name(l.Level)), components
}

// MaxOverride is the longest a change made at runtime lasts, so a forgotten TRACE can't fill the journal.
const MaxOverride = 24 * time.Hour

// Controller holds the configured levels and a change made at runtime, which reverts when it expires.
type Controller struct {
	clk        clock.Clock
	configured Levels
	log        *slog.Logger

	mu       sync.Mutex
	override *Levels
	until    time.Time
	current  atomic.Pointer[effective]
	// lines, when set, is told about every line written, for metrics.
	lines atomic.Pointer[LineCounter]
}

// LineCounter is told about every line a logger writes: its level's name and its component, or "" for none.
type LineCounter func(level, component string)

// CountLines has f told about every line written from now on.
func (c *Controller) CountLines(f LineCounter) {
	c.lines.Store(&f)
}

type effective struct {
	levels Levels
	until  time.Time // zero without a change at runtime
}

// State is what the API shows: the configured levels, the ones in effect, and when a change at runtime reverts.
type State struct {
	Configured Levels
	Effective  Levels
	Until      time.Time
}

// State returns the levels now.
func (c *Controller) State() State {
	e := c.load()
	return State{Configured: c.configured, Effective: e.levels, Until: e.until}
}

// Set changes the levels for d, after which they revert to the configured ones. via says who asked, for the log.
func (c *Controller) Set(l Levels, d time.Duration, via string) error {
	if d <= 0 || d > MaxOverride {
		return fmt.Errorf("a change lasts from a second to %s, not %s", MaxOverride, d)
	}
	from := c.load().levels
	c.mu.Lock()
	until := c.clk.Now().Add(d)
	c.override, c.until = &l, until
	c.current.Store(&effective{levels: l, until: until})
	c.mu.Unlock()
	fromLevel, fromComponents := from.Names()
	toLevel, toComponents := l.Names()
	c.log.Log(context.Background(), LevelNotice, "log levels changed", "from", fromLevel, "from_components", fromComponents,
		"to", toLevel, "to_components", toComponents, "for", d, "via", via)
	return nil
}

// Reset reverts a change made at runtime now. via says who asked, for the log.
func (c *Controller) Reset(via string) {
	if c.revert(false) {
		level, _ := c.configured.Names()
		c.log.Log(context.Background(), LevelNotice, "log levels reset", "to", level, "via", via)
	}
}

// load returns the levels in effect, reverting a change whose time is up.
func (c *Controller) load() *effective {
	e := c.current.Load()
	if !e.until.IsZero() && !c.clk.Now().Before(e.until) && c.revert(true) {
		level, _ := c.configured.Names()
		c.log.Log(context.Background(), LevelNotice, "log levels reverted", "to", level, "reason", "the change expired")
		e = c.current.Load()
	}
	return e
}

// revert drops the change made at runtime, only an expired one when expired is set, and reports whether it did.
func (c *Controller) revert(expired bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.override == nil || (expired && c.clk.Now().Before(c.until)) {
		return false
	}
	c.override, c.until = nil, time.Time{}
	c.current.Store(&effective{levels: c.configured})
	return true
}

// Options configure a logger.
type Options struct {
	Writer io.Writer
	// Format is "json" or "text".
	Format string
	Levels Levels
	Clock  clock.Clock
}

// New returns a logger and the controller of its levels.
func New(o Options) (*slog.Logger, *Controller, error) {
	if o.Clock == nil {
		o.Clock = clock.Real{}
	}
	ho := &slog.HandlerOptions{Level: slog.Level(-100), ReplaceAttr: replaceAttr}
	var inner slog.Handler
	switch o.Format {
	case "", "json":
		inner = slog.NewJSONHandler(o.Writer, ho)
	case "text":
		inner = slog.NewTextHandler(o.Writer, ho)
	default:
		return nil, nil, fmt.Errorf("unknown log format %q (want json or text)", o.Format)
	}
	c := &Controller{clk: o.Clock, configured: o.Levels}
	c.current.Store(&effective{levels: o.Levels})
	log := slog.New(&handler{inner: inner, ctl: c})
	c.log = log.With("component", Runner)
	return log, c, nil
}

// Discard returns a logger that writes nothing, for components given none.
func Discard() *slog.Logger { return slog.New(slog.DiscardHandler) }

// Or returns log, or a logger that writes nothing when log is nil.
func Or(log *slog.Logger) *slog.Logger {
	if log == nil {
		return Discard()
	}
	return log
}

// handler passes a record on when its level reaches its component's.
type handler struct {
	inner     slog.Handler
	ctl       *Controller
	component string
}

func (h *handler) Enabled(_ context.Context, l slog.Level) bool {
	return l >= h.ctl.load().levels.For(h.component)
}

// Handle writes the record, with the trace and span it was logged in when that trace is sampled, so a log line
// leads to its trace.
func (h *handler) Handle(ctx context.Context, r slog.Record) error {
	if count := h.ctl.lines.Load(); count != nil {
		(*count)(Name(r.Level), h.component)
	}
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() && sc.IsSampled() {
		r = r.Clone()
		r.AddAttrs(slog.String("trace_id", sc.TraceID().String()), slog.String("span_id", sc.SpanID().String()))
	}
	return h.inner.Handle(ctx, r)
}

func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	component := h.component
	for _, a := range attrs {
		if a.Key == "component" {
			component = a.Value.String()
		}
	}
	return &handler{inner: h.inner.WithAttrs(attrs), ctl: h.ctl, component: component}
}

func (h *handler) WithGroup(name string) slog.Handler {
	return &handler{inner: h.inner.WithGroup(name), ctl: h.ctl, component: h.component}
}

// replaceAttr names Detective's levels, writes times in UTC and durations as Go duration strings, which people read
// and LogQL's unwrap duration() parses.
func replaceAttr(groups []string, a slog.Attr) slog.Attr {
	if len(groups) == 0 {
		switch a.Key {
		case slog.LevelKey:
			if l, ok := a.Value.Any().(slog.Level); ok {
				return slog.String(slog.LevelKey, Name(l))
			}
		case slog.TimeKey:
			if a.Value.Kind() == slog.KindTime {
				return slog.Time(slog.TimeKey, a.Value.Time().UTC())
			}
		}
	}
	if a.Value.Kind() == slog.KindDuration {
		return slog.String(a.Key, a.Value.Duration().String())
	}
	if err, ok := a.Value.Any().(error); ok && a.Key == "err" {
		return slog.String(a.Key, err.Error())
	}
	return a
}
