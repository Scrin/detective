// Package webapi serves /api from the store: findings with the case and candidate behind them, feedback, the
// settings the web UI needs, and the logging levels. `detective run` and `detective serve` both use it.
package webapi

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Scrin/detective/internal/alerts"
	"github.com/Scrin/detective/internal/clock"
	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/correlate"
	"github.com/Scrin/detective/internal/finding"
	"github.com/Scrin/detective/internal/links"
	"github.com/Scrin/detective/internal/logging"
	"github.com/Scrin/detective/internal/metricml"
	"github.com/Scrin/detective/internal/server"
	"github.com/Scrin/detective/internal/store"
	"github.com/Scrin/detective/internal/version"
)

// pastFindings is how many earlier findings for the same problem a finding's detail lists.
const pastFindings = 10

// API implements server.API over a store.
type API struct {
	Store  *store.Store
	Clock  clock.Clock
	Config *config.Config
	// OnFeedback, when set, is called with each feedback recorded, for metrics.
	OnFeedback func(feedback string)
	// Log, when set, gets each feedback at NOTICE.
	Log *slog.Logger
	// Levels, when set, is what /api/log shows and changes.
	Levels *logging.Controller
	// Links, when set, builds the links into Grafana in a finding's detail.
	Links *links.Resolver

	// Pushes is set by detective run when its learned models take pushes: until it has set them up, a push is answered
	// as busy (503), which Prometheus sends again, rather than not found (404), which it drops.
	Pushes bool
	// Alerts is set by detective run when it takes Alertmanager's webhook: until it has restored the alerts it held, a
	// notification is answered as busy (503), which Alertmanager sends again, rather than not found (404), which it drops.
	Alerts bool

	overviews overviewCache
	// alerts is the alerts' intake, once the runner has set it up.
	alerts atomic.Pointer[alertsIntake]
	// metricml is the learned models' displays, once the runner has set them up.
	metricml atomic.Pointer[mlViews]
}

// MetricMLViews is what the learned models' live displays read, and where pushed samples go. Only `detective run`
// with metricml on has them.
type MetricMLViews interface {
	Wall(display metricml.Display, version int) (metricml.WallView, error)
	Jury(display metricml.Display, pin metricml.Pin) (metricml.JuryView, error)
	Pixel(display metricml.Display, version, pixel int) (metricml.PixelView, error)
	Overview() (metricml.OverviewView, error)
	SeriesDetail(key string) (metricml.SeriesDetailView, error)
	RemoteWrite(ctx context.Context, body []byte) error
	// Changes returns a channel closed at the models' next change, for the displays' stream.
	Changes() <-chan struct{}
}

// MetricMLSeries is one modelled series in detail, with the intervals it was anomalous in over the last week.
type MetricMLSeries struct {
	metricml.SeriesDetailView
	Intervals []MetricMLInterval `json:"intervals"`
}

// MetricMLInterval is a span a series was anomalous in.
type MetricMLInterval struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

// seriesIntervalsFor is how far back a series' page shows when it was anomalous; metricml.keep_intervals keeps as
// much by default.
const seriesIntervalsFor = 7 * 24 * time.Hour

// MetricMLOverview returns the models at a glance; see server.API.
func (a *API) MetricMLOverview(ctx context.Context) (any, error) {
	h := a.metricml.Load()
	if h == nil {
		return nil, errNoMetricML
	}
	v, err := h.v.Overview()
	if err != nil {
		return nil, err
	}
	out := MetricMLOverview{OverviewView: v, RecentDays: storeDays, Recent: []FamilyRecent{}}
	if a.Store == nil {
		return out, nil
	}
	started, findings, err := a.lately(ctx)
	if err != nil {
		return nil, err
	}
	out.Recent = familiesRecent(started, findings, a.Config.Notify.Alertmanager.MinSeverity)
	return out, nil
}

// MetricMLOverview is the models at a glance, with what each job and family's signals took part in lately.
type MetricMLOverview struct {
	metricml.OverviewView
	// RecentDays is how many days Recent covers; Recent, each job and family whose signals took part in candidates
	// that started in them, with those candidates' findings and their feedback, most candidates first.
	RecentDays int            `json:"recent_days"`
	Recent     []FamilyRecent `json:"recent"`
}

// FamilyRecent is the candidates one job and family's signals took part in, with their findings, those that would
// notify, and the feedback they got.
type FamilyRecent struct {
	Job         string         `json:"job"`
	Family      string         `json:"family"`
	Candidates  int            `json:"candidates"`
	Findings    int            `json:"findings"`
	WouldNotify int            `json:"would_notify"`
	Feedback    FeedbackCounts `json:"feedback"`
}

// familiesRecent counts the candidates each job and family's metricml signals took part in, once a candidate.
func familiesRecent(cands []correlate.Candidate, findings map[string]finding.Finding, min config.Severity) []FamilyRecent {
	by := map[[2]string]*FamilyRecent{}
	for _, c := range cands {
		f, judged := findings[c.ID]
		seen := map[[2]string]bool{}
		for _, s := range c.Signals {
			// The job as the Families tab has it: the worst series' job, which every series of a signal shares.
			k := [2]string{cmp.Or(s.Labels["job"], "(no job)"), s.Name}
			if s.Detector != metricml.DetectorName || seen[k] {
				continue
			}
			seen[k] = true
			r := by[k]
			if r == nil {
				r = &FamilyRecent{Job: k[0], Family: k[1]}
				by[k] = r
			}
			r.Candidates++
			if judged {
				r.Findings++
				r.Feedback.add(f.Feedback)
				if f.Notifiable(min) {
					r.WouldNotify++
				}
			}
		}
	}
	out := make([]FamilyRecent, 0, len(by))
	for _, r := range by {
		out = append(out, *r)
	}
	slices.SortFunc(out, func(a, b FamilyRecent) int {
		return cmp.Or(b.Candidates-a.Candidates, cmp.Compare(a.Job, b.Job), cmp.Compare(a.Family, b.Family))
	})
	return out
}

// MetricMLSeries returns one series in detail, with the intervals the store has of it; see server.API.
func (a *API) MetricMLSeries(ctx context.Context, key string) (any, error) {
	h := a.metricml.Load()
	if h == nil {
		return nil, errNoMetricML
	}
	d, err := h.v.SeriesDetail(key)
	if err != nil {
		return nil, err
	}
	out := MetricMLSeries{SeriesDetailView: d, Intervals: []MetricMLInterval{}}
	if a.Store != nil {
		ivs, err := a.Store.MetricMLIntervalsOf(ctx, key, a.Clock.Now().Add(-seriesIntervalsFor))
		if err != nil {
			return nil, err
		}
		for _, iv := range ivs {
			out.Intervals = append(out.Intervals, MetricMLInterval{From: iv.From, To: iv.To})
		}
	}
	return out, nil
}

type mlViews struct{ v MetricMLViews }

// AlertsReceiver takes webhook notifications: the alerts' intake, which only detective run with alerts.enabled has.
type AlertsReceiver interface {
	Receive(ctx context.Context, m alerts.Message, now time.Time) error
}

type alertsIntake struct{ r AlertsReceiver }

// SetAlerts makes the webhook's notifications go to r.
func (a *API) SetAlerts(r AlertsReceiver) { a.alerts.Store(&alertsIntake{r: r}) }

// ReceiveAlerts takes a webhook notification; see server.API.
func (a *API) ReceiveAlerts(ctx context.Context, body []byte) error {
	h := a.alerts.Load()
	switch {
	case h == nil && a.Alerts:
		return fmt.Errorf("%w: Detective is starting; Alertmanager sends it again", server.ErrBusy)
	case h == nil:
		return fmt.Errorf("%w: alerts go to detective run with alerts.enabled", server.ErrNotFound)
	}
	m, err := alerts.Parse(body)
	if err != nil {
		return fmt.Errorf("%w: %w", server.ErrInvalid, err)
	}
	if err := h.r.Receive(ctx, m, a.Clock.Now()); err != nil {
		return fmt.Errorf("%w: the alerts couldn't be kept (%w); Alertmanager sends them again", server.ErrBusy, err)
	}
	return nil
}

// SetMetricML makes the displays' endpoints read v.
func (a *API) SetMetricML(v MetricMLViews) { a.metricml.Store(&mlViews{v: v}) }

// errNoMetricML is what the displays' endpoints say where the models don't run.
var errNoMetricML = fmt.Errorf("%w: the learned models run in detective run, with metricml.enabled", server.ErrUnavailable)

// RemoteWrite gives a remote_write request to the learned models; see server.API.
func (a *API) RemoteWrite(ctx context.Context, body []byte) error {
	h := a.metricml.Load()
	switch {
	case h == nil && a.Pushes:
		return fmt.Errorf("%w: the learned models are starting; Prometheus sends it again", server.ErrBusy)
	case h == nil:
		return fmt.Errorf("%w: pushes go to the learned models, which run in detective run with metricml.enabled and metricml.push.enabled", server.ErrNotFound)
	}
	return h.v.RemoteWrite(ctx, body)
}

// MetricMLWall returns the LED wall; see server.API.
func (a *API) MetricMLWall(display server.WallDisplay, version int) (any, error) {
	h := a.metricml.Load()
	if h == nil {
		return nil, errNoMetricML
	}
	return h.v.Wall(metricml.Display(display), version)
}

// MetricMLJury returns the jury; see server.API.
func (a *API) MetricMLJury(display server.WallDisplay, pin server.JuryPin) (any, error) {
	h := a.metricml.Load()
	if h == nil {
		return nil, errNoMetricML
	}
	return h.v.Jury(metricml.Display(display), metricml.Pin(pin))
}

// MetricMLPixel returns the series at pixel in the wall's layout version, for its hover card.
func (a *API) MetricMLPixel(display server.WallDisplay, version, pixel int) (any, error) {
	h := a.metricml.Load()
	if h == nil {
		return nil, errNoMetricML
	}
	return h.v.Pixel(metricml.Display(display), version, pixel)
}

// Settings is what the web UI needs to know about the configuration.
type Settings struct {
	Version  string `json:"version"`
	Timezone string `json:"timezone"`
	// Triage is whether an LLM judges candidates: without one, candidates get no findings.
	Triage bool `json:"triage"`
	// Shadow, MinSeverity and MaxPerDay decide which findings are notified, for "would notify" and the evaluation.
	Shadow      bool     `json:"shadow"`
	MinSeverity string   `json:"min_severity"`
	MaxPerDay   int      `json:"max_per_day"`
	Feedbacks   []string `json:"feedbacks"`
	// Grafana is where links into Grafana open, when it's configured.
	Grafana *GrafanaSettings `json:"grafana,omitempty"`
	// DashboardURL opens Detective's own dashboard in Grafana, when Grafana has it.
	DashboardURL string `json:"dashboard_url,omitempty"`
	// MetricML is whether the learned models are on (metricml.enabled), so their displays have something to show.
	MetricML bool `json:"metricml"`
}

// GrafanaSettings says where links into Grafana open: the URL browsers reach it at, and the org.
type GrafanaSettings struct {
	URL   string `json:"url"`
	OrgID int64  `json:"org_id"`
}

// FindingsPage is the most findings a page of /api/findings holds, and how many it holds unless asked for fewer.
const FindingsPage = 1000

// Findings returns a page of the findings that started within since, newest first: at most limit of them
// (FindingsPage when it's 0 or more than that), after the cursor the page before gave, or from the newest when after
// is "". next is the cursor of the page after this one, "" when this is the last. A finding without an end takes its
// candidate's, which findings from before Detective ended them at a restart lack.
func (a *API) Findings(ctx context.Context, since time.Duration, after string, limit int) (_ []server.Item, next string, _ error) {
	pos, err := decodeCursor(after)
	if err != nil {
		return nil, "", fmt.Errorf("%w: after: %w", server.ErrInvalid, err)
	}
	if limit <= 0 || limit > FindingsPage {
		limit = FindingsPage
	}
	now := a.Clock.Now()
	from, to := now.Add(-since), now.Add(time.Minute)
	// One more than the page holds says whether there's a page after it.
	fs, err := a.Store.FindingsAfter(ctx, from, to, pos, limit+1)
	if err != nil {
		return nil, "", err
	}
	if len(fs) > limit {
		fs = fs[:limit]
		last := fs[limit-1]
		next = encodeCursor(store.Position{Start: last.Start, ID: last.ID})
	}
	ids := make([]string, len(fs))
	for i, f := range fs {
		ids[i] = f.ID
	}
	cs, err := a.Store.CandidatesByID(ctx, ids)
	if err != nil {
		return nil, "", err
	}
	byID := make(map[string]correlate.Candidate, len(cs))
	for _, c := range cs {
		byID[c.ID] = c.Candidate
	}
	items := make([]server.Item, 0, len(fs))
	for _, f := range fs {
		c, ok := byID[f.ID]
		if f.End.IsZero() {
			f.End = c.End
		}
		it := a.item(f)
		if ok {
			for _, s := range c.Signals {
				if !slices.Contains(it.Detectors, s.Detector) {
					it.Detectors = append(it.Detectors, s.Detector)
				}
				if !slices.Contains(it.SignalNames, s.Name) {
					it.SignalNames = append(it.SignalNames, s.Name)
				}
			}
		}
		items = append(items, it)
	}
	return items, next, nil
}

// encodeCursor writes a position in a list as an opaque cursor, safe in a URL.
func encodeCursor(p store.Position) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(p.Start.UnixMilli(), 10) + " " + p.ID))
}

// decodeCursor reads a cursor encodeCursor wrote; "" is the start of the list.
func decodeCursor(c string) (store.Position, error) {
	if c == "" {
		return store.Position{}, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return store.Position{}, errors.New("not a cursor this API gave")
	}
	ms, id, ok := strings.Cut(string(b), " ")
	n, err := strconv.ParseInt(ms, 10, 64)
	if !ok || err != nil || id == "" {
		return store.Position{}, errors.New("not a cursor this API gave")
	}
	return store.Position{Start: time.UnixMilli(n).UTC(), ID: id}, nil
}

// Finding returns a finding by its ID or short ID, with its case, its candidate and the earlier findings for the
// same problem: the same signal on the same thing, by any detector.
func (a *API) Finding(ctx context.Context, id string) (server.Detail, error) {
	f, cs, err := a.Store.Finding(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return server.Detail{}, server.ErrNotFound
	}
	if err != nil {
		return server.Detail{}, err
	}
	d := server.Detail{Case: cs, Earlier: []server.Item{}, Past: []server.Item{}}
	c, err := a.Store.Candidate(ctx, f.ID)
	switch {
	case err == nil:
		d.Candidate = c.Candidate
		if f.End.IsZero() {
			f.End = c.End
		}
	case !errors.Is(err, store.ErrNotFound):
		return server.Detail{}, err
	}
	d.Finding = a.item(f)
	if f.Judgements() > 1 {
		earlier, err := a.Store.Judgements(ctx, f.ID)
		if err != nil {
			return server.Detail{}, err
		}
		for _, j := range earlier {
			d.Earlier = append(d.Earlier, a.item(j.Finding))
		}
	}
	if b := a.Links.Builder(ctx); b != nil {
		now := a.Clock.Now()
		d.Links = &links.Links{Signals: [][]links.Link{}, Trace: b.Trace(f.TraceID, f.Start, now)}
		if c, ok := d.Candidate.(correlate.Candidate); ok {
			d.Links.Signals = b.Signals(c.Signals, c.End, now)
		}
	}
	past, err := a.Store.PastFindings(ctx, correlate.Related(f.Fingerprint), f.Start, pastFindings)
	if err != nil {
		return server.Detail{}, err
	}
	for _, p := range past {
		d.Past = append(d.Past, a.item(p))
	}
	return d, nil
}

// Candidates returns the candidates that started within since, newest first, each with its finding if it has one.
func (a *API) Candidates(ctx context.Context, since time.Duration) ([]server.CandidateItem, error) {
	now := a.Clock.Now()
	from, to := now.Add(-since), now.Add(time.Minute)
	cs, err := a.Store.Candidates(ctx, from, to, 1000)
	if err != nil {
		return nil, err
	}
	fs, err := a.Store.Findings(ctx, from, to, 1000)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]finding.Finding, len(fs))
	for _, f := range fs {
		byID[f.ID] = f
	}
	items := make([]server.CandidateItem, 0, len(cs))
	for _, c := range cs {
		var f *finding.Finding
		if found, ok := byID[c.ID]; ok {
			f = &found
		}
		items = append(items, a.candidateItem(c.Candidate, f, now))
	}
	return items, nil
}

// Candidate returns a candidate by its ID or short ID, with its finding and links into Grafana.
func (a *API) Candidate(ctx context.Context, id string) (server.CandidateDetail, error) {
	c, err := a.Store.Candidate(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return server.CandidateDetail{}, server.ErrNotFound
	}
	if err != nil {
		return server.CandidateDetail{}, err
	}
	var f *finding.Finding
	switch found, err := a.Store.FindingOf(ctx, c.ID); {
	case err == nil:
		f = &found
	case !errors.Is(err, store.ErrNotFound):
		return server.CandidateDetail{}, err
	}
	now := a.Clock.Now()
	it := a.candidateItem(c.Candidate, f, now)
	d := server.CandidateDetail{Candidate: c.Candidate, ShortID: it.ShortID, Entity: it.Entity, Triage: it.Triage, Finding: it.Finding}
	if b := a.Links.Builder(ctx); b != nil {
		d.Links = &links.Links{Signals: b.Signals(c.Signals, c.End, now)}
		if f != nil {
			d.Links.Trace = b.Trace(f.TraceID, f.Start, now)
		}
	}
	return d, nil
}

func (a *API) candidateItem(c correlate.Candidate, f *finding.Finding, now time.Time) server.CandidateItem {
	it := server.CandidateItem{
		ID: c.ID, ShortID: c.Short(), Fingerprint: c.Fingerprint, Start: c.Start, End: c.End, LastActive: c.LastActive,
		Title: c.Title, Critical: c.Critical, Entity: map[string]string{}, Signals: len(c.Signals), Detectors: []string{},
	}
	if len(c.Signals) > 0 {
		it.Entity = c.Primary().Entity.Labels()
	}
	for _, s := range c.Signals {
		if !slices.Contains(it.Detectors, s.Detector) {
			it.Detectors = append(it.Detectors, s.Detector)
		}
	}
	it.Suppressed = c.Suppressed
	switch {
	case f != nil:
		if f.End.IsZero() {
			f.End = c.End
		}
		item := a.item(*f)
		it.Triage, it.Finding = server.TriageDone, &item
	case c.Suppressed != nil && c.Suppressed.Action == config.SuppressSkipTriage:
		it.Triage = server.TriageSuppressed
	case a.Config.LLM == nil:
		it.Triage = server.TriageOff
	case now.Sub(c.Start) < finding.TriageWindow:
		it.Triage = server.TriageWaiting
	default:
		it.Triage = server.TriageMissed
	}
	return it
}

// Feedback records feedback on a finding, given by its ID or short ID. via says where it came from, for the log;
// the note itself isn't logged, as it can name people.
func (a *API) Feedback(ctx context.Context, id, feedback, note, via string) error {
	f, _, err := a.Store.Finding(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return server.ErrNotFound
	}
	if err != nil {
		return err
	}
	if err := a.Store.SetFeedback(ctx, f.ID, feedback, note, a.Clock.Now()); err != nil {
		return err
	}
	if a.OnFeedback != nil {
		a.OnFeedback(feedback)
	}
	logging.Or(a.Log).Log(ctx, logging.LevelNotice, "feedback", "finding", f.Short(), "feedback", feedback, "note_given", note != "",
		"note_length", len(note), "via", via, "title", f.Verdict.Title)
	return nil
}

// defaultLogChange is how long a change of the logging levels lasts when the request doesn't say.
const defaultLogChange = time.Hour

// LogLevels returns the logging levels: configured, in effect, and when a change reverts.
func (a *API) LogLevels() (server.LogState, error) {
	if a.Levels == nil {
		return server.LogState{}, fmt.Errorf("%w: this process doesn't let its log levels change", server.ErrUnavailable)
	}
	st := a.Levels.State()
	return server.LogState{
		Configured: levels(st.Configured), Effective: levels(st.Effective), Until: st.Until,
		Levels: logging.Names, Components: logging.Components, MaxFor: logging.MaxOverride.String(),
	}, nil
}

// SetLogLevels changes the logging levels for l.For, an hour by default.
func (a *API) SetLogLevels(l server.LogLevels, via string) (server.LogState, error) {
	if a.Levels == nil {
		return a.LogLevels()
	}
	parsed, err := logging.ParseLevels(l.Level, l.Components)
	if err != nil {
		return server.LogState{}, fmt.Errorf("%w: %w", server.ErrInvalid, err)
	}
	d := defaultLogChange
	if l.For != "" {
		if d, err = time.ParseDuration(l.For); err != nil {
			return server.LogState{}, fmt.Errorf("%w: for: %w", server.ErrInvalid, err)
		}
	}
	if err := a.Levels.Set(parsed, d, via); err != nil {
		return server.LogState{}, fmt.Errorf("%w: for: %w", server.ErrInvalid, err)
	}
	return a.LogLevels()
}

// ResetLogLevels reverts the logging levels to the configured ones now.
func (a *API) ResetLogLevels(via string) (server.LogState, error) {
	if a.Levels != nil {
		a.Levels.Reset(via)
	}
	return a.LogLevels()
}

func levels(l logging.Levels) server.LogLevels {
	level, components := l.Names()
	return server.LogLevels{Level: level, Components: components}
}

// Settings returns what the web UI needs to know about the configuration.
func (a *API) Settings(ctx context.Context) any {
	n := a.Config.Notify
	s := Settings{
		Version:     version.String(),
		Timezone:    a.Config.Location.String(),
		Triage:      a.Config.LLM != nil,
		Shadow:      n.Shadow,
		MinSeverity: string(n.Alertmanager.MinSeverity),
		MaxPerDay:   n.Alertmanager.MaxPerDay,
		Feedbacks:   finding.Feedbacks,
		MetricML:    a.Config.MetricML.Enabled,
	}
	if g := a.Config.Sources.Grafana; g != nil {
		s.Grafana = &GrafanaSettings{URL: g.LinksURL(), OrgID: g.LinksOrgID()}
		s.DashboardURL = a.Links.Dashboard(ctx)
	}
	return s
}

func (a *API) item(f finding.Finding) server.Item {
	return server.Item{Finding: f, ShortID: f.Short(), WouldNotify: f.Notifiable(a.Config.Notify.Alertmanager.MinSeverity)}
}
