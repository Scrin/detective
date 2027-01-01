package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/common/model"
	"go.yaml.in/yaml/v3"
)

// Detector defaults.
const (
	DefaultInterval       = time.Minute
	DefaultLag            = time.Minute
	DefaultBaselineDays   = 14
	DefaultThreshold      = 6.0
	DefaultPersist        = 5
	DefaultHorizon        = 24 * time.Hour
	DefaultCriticalWithin = 4 * time.Hour
)

// Detectors a signal can feed.
const (
	DetectorDeviation  = "deviation"
	DetectorShift      = "shift"
	DetectorSaturation = "saturation"
	DetectorAbsence    = "absence"
	DetectorRestart    = "restart"
	DetectorHealth     = "health"
	// DetectorVersion and DetectorReload record changes rather than raising signals: a label such as a version or
	// image changing, and a reload timestamp moving.
	DetectorVersion = "version"
	DetectorReload  = "reload"
)

// Detectors lists every detector a signal can name.
var Detectors = []string{DetectorDeviation, DetectorShift, DetectorSaturation, DetectorAbsence, DetectorRestart, DetectorHealth, DetectorVersion, DetectorReload}

// Directions of change that matter.
const (
	DirectionUp   = "up"
	DirectionDown = "down"
	DirectionBoth = "both"
)

// Restart modes: what a restart signal's value is.
const (
	RestartStartTime = "start_time"
	RestartCounter   = "counter"
)

// What detect.ordinary_bursts can be.
const (
	OrdinaryOff  = "off"
	OrdinaryMark = "mark"
)

// Units a signal's values can have; they only change how values are written in summaries.
var Units = []string{"", "ratio", "bytes", "seconds", "cores", "per_second", "count"}

// Detect configures the detectors.
type Detect struct {
	// Interval is how often signals are evaluated. It's raised to the scrape interval when that's longer.
	Interval model.Duration `yaml:"interval"`
	// Lag is how far behind now evaluation runs, so samples on their way through remote write have landed.
	Lag model.Duration `yaml:"lag"`
	// BaselineDays is how much history seasonal baselines use.
	BaselineDays int `yaml:"baseline_days"`
	// Threshold is the robust z-score a deviation must reach.
	Threshold float64 `yaml:"threshold"`
	// Persist is how many evaluations in a row a condition must hold to start or end a signal.
	Persist int `yaml:"persist"`
	// Horizon is how far ahead saturation forecasts look.
	Horizon model.Duration `yaml:"horizon"`
	// CriticalWithin is the forecast time to exhaustion that justifies critical on its own.
	CriticalWithin model.Duration `yaml:"critical_within"`
	// Disable lists shipped catalogue signals to skip.
	Disable []string `yaml:"disable"`
	// OrdinaryBursts is the trial rule for bursts that are ordinary for their series: OrdinaryOff, or OrdinaryMark to
	// mark the candidates it would hold back from triage, changing nothing else.
	OrdinaryBursts string `yaml:"ordinary_bursts"`
	// Traces is the detector of new kinds of error in traces (internal/traces).
	Traces DetectTraces `yaml:"traces"`
}

// DetectTraces configures the detector of new kinds of error in traces: an error pattern, a service's failing operation
// and its message, it hasn't shown in KnownDays. It reads Tempo with TraceQL metrics.
type DetectTraces struct {
	// Enabled turns it off when false; unset, it's on whenever sources.tempo is.
	Enabled *bool `yaml:"enabled"`
	// KnownDays is how long a pattern stays known after it was last seen.
	KnownDays int `yaml:"known_days"`
	// IgnoreServices lists services, by service.name, whose errors it leaves out.
	IgnoreServices []string `yaml:"ignore_services"`
	// CloseAfter is how long a signal stays after its pattern's last error span.
	CloseAfter model.Duration `yaml:"close_after"`
	// Open lets a new pattern that lasts open a candidate of its own.
	Open DetectTracesOpen `yaml:"open"`
}

// DetectTracesOpen is when a trace signal, which otherwise only joins other detectors' candidates, may open one of its
// own: its pattern has failed in at least MinMinutes separate minutes and still fails SustainedFor after it began.
type DetectTracesOpen struct {
	Enabled      bool           `yaml:"enabled"`
	SustainedFor model.Duration `yaml:"sustained_for"`
	MinMinutes   int            `yaml:"min_minutes"`
	// MaxPerDay caps the signals that may open a candidate in 24 hours, across restarts; 0 is no cap.
	MaxPerDay int `yaml:"max_per_day"`
}

// On reports whether the detector runs, with tempo whether sources.tempo is set.
func (t DetectTraces) On(tempo bool) bool { return tempo && (t.Enabled == nil || *t.Enabled) }

func (d *Detect) UnmarshalYAML(unmarshal func(any) error) error {
	*d = DefaultDetect()
	type plain Detect
	return unmarshal((*plain)(d))
}

// DefaultDetect returns the detector defaults.
func DefaultDetect() Detect {
	return Detect{
		Interval:       model.Duration(DefaultInterval),
		Lag:            model.Duration(DefaultLag),
		BaselineDays:   DefaultBaselineDays,
		Threshold:      DefaultThreshold,
		Persist:        DefaultPersist,
		Horizon:        model.Duration(DefaultHorizon),
		CriticalWithin: model.Duration(DefaultCriticalWithin),
		OrdinaryBursts: OrdinaryOff,
		Traces: DetectTraces{
			KnownDays: 7, CloseAfter: model.Duration(30 * time.Minute),
			Open: DetectTracesOpen{SustainedFor: model.Duration(15 * time.Minute), MinMinutes: 5, MaxPerDay: 3},
		},
	}
}

func (d *Detect) validate() error {
	var errs []error
	if d.Interval < model.Duration(10*time.Second) {
		errs = append(errs, errors.New("interval: must be at least 10s"))
	}
	if d.Lag < 0 {
		errs = append(errs, errors.New("lag: must not be negative"))
	}
	if d.BaselineDays < 2 || d.BaselineDays > 90 {
		errs = append(errs, errors.New("baseline_days: must be between 2 and 90"))
	}
	if d.Threshold < 2 {
		errs = append(errs, errors.New("threshold: must be at least 2; lower values flag ordinary noise"))
	}
	if d.Persist < 1 {
		errs = append(errs, errors.New("persist: must be at least 1"))
	}
	if d.Horizon <= 0 || d.CriticalWithin <= 0 || d.CriticalWithin > d.Horizon {
		errs = append(errs, errors.New("horizon and critical_within: must be positive, and critical_within no longer than horizon"))
	}
	if d.OrdinaryBursts != OrdinaryOff && d.OrdinaryBursts != OrdinaryMark {
		errs = append(errs, fmt.Errorf("ordinary_bursts: must be %s or %s, not %q", OrdinaryOff, OrdinaryMark, d.OrdinaryBursts))
	}
	if d.Traces.KnownDays < 1 || d.Traces.KnownDays > 90 {
		errs = append(errs, errors.New("traces.known_days: must be between 1 and 90"))
	}
	if d.Traces.CloseAfter < model.Duration(time.Minute) {
		errs = append(errs, errors.New("traces.close_after: must be at least 1m"))
	}
	if d.Traces.Open.SustainedFor < model.Duration(time.Minute) {
		errs = append(errs, errors.New("traces.open.sustained_for: must be at least 1m"))
	}
	if d.Traces.Open.MinMinutes < 1 {
		errs = append(errs, errors.New("traces.open.min_minutes: must be at least 1"))
	}
	if d.Traces.Open.MaxPerDay < 0 {
		errs = append(errs, errors.New("traces.open.max_per_day: must not be negative; 0 means no cap"))
	}
	return errors.Join(errs...)
}

// Signal is a PromQL query whose result series the detectors watch. The shipped catalogue and custom_signals use
// the same schema; a custom signal with a catalogue signal's name replaces it.
type Signal struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
	// PromQL may use <by>, replaced with the entity labels plus Keep, and <window>, replaced with a rate window of
	// at least four scrape intervals. {{by}} and {{window}} work too, where the config isn't itself a template.
	PromQL string `yaml:"promql"`
	// LogQL is a Loki metric query, instead of PromQL. It takes the same placeholders.
	LogQL string `yaml:"logql"`
	// Requires names a metric that shows the signal applies: the one its query reads or, when that one appears only
	// with its first event, as a counter with labels does, one the component always has, such as its build_info. The
	// signal is skipped, and says so, while it has no series; Detective checks again every 10 minutes.
	Requires  string   `yaml:"requires"`
	Detectors []string `yaml:"detectors"`
	// Direction is which way a change matters for deviation and shift: up, down or both.
	Direction string `yaml:"direction"`
	// MinDelta is the smallest absolute change that counts, however unusual it is statistically. For the health
	// detector it's the smallest value that counts.
	MinDelta float64 `yaml:"min_delta"`
	// MinRelative is the smallest change that counts, as a factor of the usual value either way: 1 means double, or
	// half; 0.5 means half again, or a third less.
	MinRelative float64 `yaml:"min_relative"`
	Unit        string  `yaml:"unit"`
	// Keep lists labels besides the entity's that tell series apart, such as mountpoint.
	Keep []string `yaml:"keep"`
	// Levels replaces the entity mapping's label lists for this signal, such as service for span metrics.
	Levels *Levels `yaml:"levels"`
	// Require drops series that don't resolve down to this level: scope, group or workload.
	Require string `yaml:"require"`
	// Limit is the value that means full, for the saturation detector.
	Limit float64 `yaml:"limit"`
	// Restart says what the value is for the restart detector: a start_time timestamp or a restart counter.
	Restart string `yaml:"restart"`
	// Critical marks a signal whose firing justifies critical severity on its own.
	Critical bool `yaml:"critical"`
	// VersionLabel is the label the version detector watches, such as version or image.
	VersionLabel string `yaml:"version_label"`
}

var signalNameRE = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

func (s *Signal) validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	if !signalNameRE.MatchString(s.Name) {
		add("name: %q must be lower case letters, digits and underscores", s.Name)
	}
	if (strings.TrimSpace(s.PromQL) == "") == (strings.TrimSpace(s.LogQL) == "") {
		add("set either promql or logql")
	}
	if len(s.Detectors) == 0 {
		s.Detectors = []string{DetectorDeviation}
	}
	for _, d := range s.Detectors {
		if !slices.Contains(Detectors, d) {
			add("detectors: unknown %q (want %s)", d, strings.Join(Detectors, ", "))
		}
	}
	if s.Direction == "" {
		s.Direction = DirectionBoth
	}
	if !slices.Contains([]string{DirectionUp, DirectionDown, DirectionBoth}, s.Direction) {
		add("direction: unknown %q (want up, down or both)", s.Direction)
	}
	if s.MinDelta < 0 {
		add("min_delta: must not be negative")
	}
	if s.MinRelative < 0 {
		add("min_relative: must not be negative")
	}
	if !slices.Contains(Units, s.Unit) {
		add("unit: unknown %q (want one of %s)", s.Unit, strings.Join(Units[1:], ", "))
	}
	if s.Require != "" && !slices.Contains([]string{"scope", "group", "workload"}, s.Require) {
		add("require: unknown %q (want scope, group or workload)", s.Require)
	}
	if slices.Contains(s.Detectors, DetectorSaturation) && s.Limit <= 0 {
		add("limit: the saturation detector needs a positive limit")
	}
	if slices.Contains(s.Detectors, DetectorVersion) && s.VersionLabel == "" {
		add("version_label: the version detector needs the label to watch")
	}
	if slices.Contains(s.Detectors, DetectorRestart) {
		if s.Restart == "" {
			s.Restart = RestartStartTime
		}
		if s.Restart != RestartStartTime && s.Restart != RestartCounter {
			add("restart: unknown %q (want start_time or counter)", s.Restart)
		}
	}
	return errors.Join(errs...)
}

func validateSignals(signals []Signal) error {
	var errs []error
	seen := map[string]bool{}
	for i := range signals {
		s := &signals[i]
		field := fmt.Sprintf("[%d]", i)
		if s.Name != "" {
			field = fmt.Sprintf("[%d] (%s)", i, s.Name)
		}
		if seen[s.Name] {
			errs = append(errs, fmt.Errorf("%s: name used twice", field))
		}
		seen[s.Name] = true
		if err := s.validate(); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", field, err))
		}
	}
	return errors.Join(errs...)
}

// Scope is a set of log streams Detective analyses. Logs are analysed only for listed scopes; metrics for
// everything.
type Scope struct {
	Name string `yaml:"name"`
	// Logs is a LogQL stream selector, and filters after it for reading only some of the streams' lines, such as
	// |~ "(?i)error" or | detected_level="error". The selector must narrow the streams: `{}` and match-anything
	// selectors are refused, because they would make Detective read everything.
	Logs string `yaml:"logs"`
	// Mask lists what's replaced with stable placeholders before anything reaches the LLM: ip, email, url (whole
	// URLs, also JSON-escaped or percent-encoded inside another URL).
	Mask []string `yaml:"mask"`
	// MaskPatterns adds masks of your own, as a placeholder name and a regular expression, such as
	// matrix_id: '@[a-z0-9._=/+-]+:[a-z0-9.-]+'. Every scope's masks, these and Mask's, apply to all text sent to
	// the LLM.
	MaskPatterns map[string]string `yaml:"mask_patterns"`
}

// Redact masks what's sent to the LLM, whatever the scopes. Secrets are always masked.
type Redact struct {
	// Mask lists built-in masks, as a scope's mask does: ip, email, url.
	Mask []string `yaml:"mask"`
	// MaskPatterns adds masks of your own, as a placeholder name and a regular expression.
	MaskPatterns map[string]string `yaml:"mask_patterns"`
	// MaskLabels lists labels whose values are masked wherever they're written, such as a home automation entity's
	// friendly name, which may name a person or a place: each in the jobs given, or every job's.
	MaskLabels []MaskLabel `yaml:"mask_labels"`
}

// MaskLabel is a label whose values are masked: in the series of the jobs listed, or of every job without any.
type MaskLabel struct {
	Label string   `yaml:"label"`
	Jobs  []string `yaml:"jobs"`
}

// LabelJobs returns each masked label's jobs, nil for a label masked in every job, as one entry without jobs makes it.
func (r Redact) LabelJobs() map[string][]string {
	if len(r.MaskLabels) == 0 {
		return nil
	}
	out := map[string][]string{}
	var every []string
	for _, m := range r.MaskLabels {
		if len(m.Jobs) == 0 {
			every = append(every, m.Label)
		}
		for _, j := range m.Jobs {
			if !slices.Contains(out[m.Label], j) {
				out[m.Label] = append(out[m.Label], j)
			}
		}
	}
	for _, l := range every {
		out[l] = nil
	}
	return out
}

// BuiltinMasks are the masks redact and a scope can name in mask.
var BuiltinMasks = []string{"ip", "email", "url"}

var (
	scopeNameRE = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)
	maskNameRE  = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	labelNameRE = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	matcherRE   = regexp.MustCompile("([A-Za-z_]\\w*)\\s*(=~|!~|!=|=)\\s*(" + stringPattern + ")")
)

func validateScopes(scopes []Scope) error {
	var errs []error
	seen := map[string]bool{}
	for i, s := range scopes {
		field := fmt.Sprintf("[%d]", i)
		if !scopeNameRE.MatchString(s.Name) {
			errs = append(errs, fmt.Errorf("%s.name: %q must be lower case letters, digits, - and _", field, s.Name))
		}
		if seen[s.Name] {
			errs = append(errs, fmt.Errorf("%s.name: %q used twice", field, s.Name))
		}
		seen[s.Name] = true
		if err := validateLogs(s.Logs); err != nil {
			errs = append(errs, fmt.Errorf("%s.logs: %w", field, err))
		}
		errs = append(errs, validateMasks(field+".", s.Mask, s.MaskPatterns)...)
	}
	return errors.Join(errs...)
}

// validateMasks checks a list of built-in masks and patterns of one's own; prefix goes before each field's name.
func validateMasks(prefix string, mask []string, patterns map[string]string) []error {
	var errs []error
	for _, m := range mask {
		if !slices.Contains(BuiltinMasks, m) {
			errs = append(errs, fmt.Errorf("%smask: unknown %q (want ip, email or url)", prefix, m))
		}
	}
	for name, pattern := range patterns {
		switch re, err := regexp.Compile(pattern); {
		case !maskNameRE.MatchString(name) || slices.Contains(BuiltinMasks, name):
			errs = append(errs, fmt.Errorf("%smask_patterns: name %q must be lower case letters, digits and _, and not ip, email or url", prefix, name))
		case err != nil:
			errs = append(errs, fmt.Errorf("%smask_patterns.%s: %w", prefix, name, err))
		case re.MatchString(""):
			errs = append(errs, fmt.Errorf("%smask_patterns.%s: %q matches empty text; it must match the thing to hide", prefix, name, pattern))
		}
	}
	return errs
}

// Filtered reports whether the scope reads only some of its streams' lines.
func (s Scope) Filtered() bool {
	_, filters, _ := splitLogs(s.Logs)
	return strings.TrimSpace(decolorizeRE.ReplaceAllString(filters, "")) != ""
}

// logsRE is a stream selector and what follows it; filtersRE, the filters that leave lines and labels as they are:
// line filters, label filters, which work on structured metadata such as detected_level without a parser, and
// decolorize, which lets a line filter find words that programs colour.
var (
	decolorizeRE = regexp.MustCompile(`^\|\s*decolorize\b`)
	logsRE       = regexp.MustCompile("(?s)^(\\{(?:[^\"`{}]|" + stringPattern + ")*\\})\\s*(.*)$")
	filtersRE    = regexp.MustCompile(`(?s)^(?:\|\s*decolorize\b\s*)?(?:(?:` + lineFilter + `|\|\s*` + labelFilter + `(?:(?:\s*,\s*|\s+(?:and|or)\s+)` + labelFilter + `)*)\s*)*$`)
)

const (
	stringPattern = "(?:\"(?:[^\"\\\\]|\\\\.)*\"|`[^`]*`)"
	lineFilter    = `(?:\|=|!=|\|~|!~)\s*` + stringPattern + `(?:\s+or\s+` + stringPattern + `)*`
	labelFilter   = `[A-Za-z_]\w*\s*(?:=~|!~|!=|=)\s*` + stringPattern
)

// splitLogs splits a scope's query into its stream selector and the filters after it. ok is false when it doesn't
// start with a selector.
func splitLogs(logs string) (selector, filters string, ok bool) {
	m := logsRE.FindStringSubmatch(strings.TrimSpace(logs))
	if m == nil {
		return "", "", false
	}
	return m[1], strings.TrimSpace(m[2]), true
}

// validateLogs accepts a stream selector with at least one matcher that narrows the streams, and filters after it.
func validateLogs(logs string) error {
	sel, filters, ok := splitLogs(logs)
	if !ok {
		return fmt.Errorf("%q isn't a stream selector such as {namespace=\"shop\"}", logs)
	}
	if !filtersRE.MatchString(filters) {
		return fmt.Errorf("%q after the stream selector isn't only filters, such as |~ \"(?i)error\" or | detected_level=\"error\"; parsers and formats aren't taken, "+
			"as they change the lines or their labels", filters)
	}
	for _, m := range matcherRE.FindAllStringSubmatch(sel, -1) {
		value := m[3][1 : len(m[3])-1]
		switch m[2] {
		case "=":
			if value != "" {
				return nil
			}
		case "=~":
			if value != "" && value != ".*" && value != ".+" {
				return nil
			}
		}
	}
	return fmt.Errorf("%s would match every stream; name the streams to analyse, such as {namespace=\"shop\"}", sel)
}

// ParseSignals decodes and validates a list of signals, such as the shipped catalogue.
func ParseSignals(b []byte) ([]Signal, error) {
	var signals []Signal
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&signals); err != nil && !errors.Is(err, io.EOF) {
		return nil, errors.New(goTypeRE.ReplaceAllString(err.Error(), ""))
	}
	return signals, validateSignals(signals)
}
