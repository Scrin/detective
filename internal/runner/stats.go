package runner

import (
	"cmp"
	"maps"
	"math"
	"slices"
	"time"

	dto "github.com/prometheus/client_model/go"

	"github.com/Scrin/detective/internal/config"
	"github.com/Scrin/detective/internal/conn"
	"github.com/Scrin/detective/internal/detect"
)

// Stats is the runner's state for the Status page, as of the last evaluation: how it's set up, and what it counted
// since it started, the same numbers /metrics has.
type Stats struct {
	Setup      Setup           `json:"setup"`
	Start      StartStats      `json:"start"`
	Evaluation EvaluationStats `json:"evaluation"`
	Signals    []SignalStats   `json:"signals"`
	Scopes     []ScopeStats    `json:"scopes"`
	Templates  TemplateStats   `json:"templates"`
	Triage     TriageStats     `json:"triage"`
	LLM        LLMStats        `json:"llm"`
	Delivery   DeliveryStats   `json:"delivery"`
	// MetricML is the learned models, with metricml.enabled.
	MetricML *MetricMLStats `json:"metricml,omitempty"`
	// Alerts is the alerts from Alertmanager's webhook, with alerts.enabled.
	Alerts *AlertsStats `json:"alerts,omitempty"`
	// Logged counts the lines Detective logged, by level.
	Logged map[string]int `json:"logged"`
}

// Setup is how Detective is set up: where it reads from, which models judge, and how it notifies.
type Setup struct {
	Sources []SourceInfo `json:"sources"`
	// Lag is how far behind now evaluations run, so late data has arrived.
	Lag string `json:"lag"`
	// Model, ClassifyModel and Prompt are the LLM's, when there is one.
	Model         string `json:"model,omitempty"`
	ClassifyModel string `json:"classify_model,omitempty"`
	Prompt        string `json:"prompt,omitempty"`
	MinSeverity   string `json:"min_severity"`
	MaxPerDay     int    `json:"max_per_day"`
}

// SourceInfo is a backend Detective reads or writes: its name, its host, and what it's reached through, if
// anything. No paths or credentials.
type SourceInfo struct {
	Name string `json:"name"`
	Host string `json:"host"`
	Via  string `json:"via,omitempty"`
}

// StartStats is how the last start went: how long it took, and the signals whose history it restored from the store
// or read whole.
type StartStats struct {
	Seconds   float64 `json:"seconds"`
	Restored  int     `json:"restored"`
	ReadWhole int     `json:"read_whole"`
}

// EvaluationStats counts evaluations and queries since the start.
type EvaluationStats struct {
	// Seconds is how long the last evaluation took.
	Seconds    float64        `json:"seconds"`
	OK         int            `json:"ok"`
	Failed     int            `json:"failed"`
	ReadErrors int            `json:"read_errors"`
	Queries    []BackendStats `json:"queries"`
}

// BackendStats counts the requests to one backend, triage's tools included.
type BackendStats struct {
	Backend string `json:"backend"`
	OK      int    `json:"ok"`
	Errors  int    `json:"errors"`
}

// SignalStats is one watched signal at the last evaluation.
type SignalStats struct {
	Name      string   `json:"name"`
	Detectors []string `json:"detectors"`
	// Source is metrics or logs, where its query runs.
	Source  string  `json:"source"`
	Series  int     `json:"series"`
	Seconds float64 `json:"seconds"`
	Active  int     `json:"active"`
}

// ScopeStats is one log scope's reads since the start, and how far behind now the last good one ended.
type ScopeStats struct {
	Name        string    `json:"name"`
	Lines       int       `json:"lines"`
	Reads       int       `json:"reads"`
	ReadsFailed int       `json:"reads_failed"`
	Truncated   int       `json:"truncated"`
	Templates   int       `json:"templates_created"`
	LastRead    time.Time `json:"last_read,omitzero"`
	Lag         float64   `json:"lag"`
}

// TemplateStats is the log template catalogue and its classification.
type TemplateStats struct {
	Known   int `json:"known"`
	Waiting int `json:"waiting"`
	// OldestWait is how long the template that has waited longest for the classifier has waited, in seconds.
	OldestWait float64 `json:"oldest_wait"`
	// Classified counts the classifier's answers since the start, by class; FellBack, templates decided by keywords.
	Classified map[string]int `json:"classified"`
	FellBack   int            `json:"fell_back"`
}

// TriageStats is triage's queue now, and its last result.
type TriageStats struct {
	Waiting int         `json:"waiting"`
	Judging int         `json:"judging"`
	Oldest  time.Time   `json:"oldest,omitzero"`
	Last    *LastTriage `json:"last,omitempty"`
	// Judgements counts them since the start, by verdict.
	Judgements map[string]int `json:"judgements"`
}

// LastTriage is the last triage that ended: when, how long it took, and its finding's verdict or its error.
type LastTriage struct {
	At       time.Time `json:"at"`
	Seconds  float64   `json:"seconds"`
	ShortID  string    `json:"short_id"`
	Verdict  string    `json:"verdict"`
	Severity string    `json:"severity"`
	Error    string    `json:"error,omitempty"`
}

// LLMStats counts the LLM's requests since the start.
type LLMStats struct {
	Purposes []PurposeStats `json:"purposes"`
	// Errors counts failed requests by class: timeout, rate_limited, server and so on.
	Errors map[string]int `json:"errors"`
	// PacingWait is the mean wait for requests_per_minute, in seconds, over Paced attempts.
	PacingWait float64 `json:"pacing_wait"`
	Paced      int     `json:"paced"`
	// Currency is llm.currency, the unit of the purposes' Cost. Priced says whether llm.prices has any price.
	Currency string `json:"currency,omitempty"`
	Priced   bool   `json:"priced"`
	// Unpriced names the models whose requests since the start had no cost: no price in llm.prices, and none reported.
	Unpriced []string `json:"unpriced"`
}

// PurposeStats counts the LLM requests for one purpose: triage, rejudge or classify. Tokens are prompt and
// completion; CachedTokens, the prompt's from the provider's cache; Cost, what they cost, in LLMStats.Currency.
type PurposeStats struct {
	Purpose      string  `json:"purpose"`
	OK           int     `json:"ok"`
	Errors       int     `json:"errors"`
	Retries      int     `json:"retries"`
	Tokens       int     `json:"tokens"`
	PromptTokens int     `json:"prompt_tokens"`
	CachedTokens int     `json:"cached_tokens"`
	Cost         float64 `json:"cost"`
}

// DeliveryStats is what Detective sent since the start, and what waits.
type DeliveryStats struct {
	Sent   int `json:"sent"`
	Failed int `json:"failed"`
	Unsent int `json:"unsent"`
	// LastDay counts the notifications of the last 24 hours, which max_per_day caps.
	LastDay int `json:"last_day"`
	// Decisions counts the notification gate's decisions since the start.
	Decisions     map[string]int      `json:"decisions"`
	Alertmanagers []AlertmanagerStats `json:"alertmanagers"`
	// Firing are the alerts of the open findings that fire, or in shadow mode would, the longest firing first.
	Firing []FiringAlert `json:"firing"`
	// Annotations says whether annotations are written; Written counts them by op since the start.
	Annotations      string         `json:"annotations"`
	Written          map[string]int `json:"annotations_written"`
	AnnotationErrors int            `json:"annotation_errors"`
}

// FiringAlert is the alert of an open finding that fires, or in shadow mode would: the finding's short ID, the
// alert's severity, and since when. Not its title: the status carries no text the LLM wrote from logs.
type FiringAlert struct {
	Finding  string    `json:"finding"`
	Severity string    `json:"severity"`
	Since    time.Time `json:"since"`
	Shadow   bool      `json:"shadow,omitempty"`
}

// AlertmanagerStats is one Alertmanager's posts since the start, and the last one.
type AlertmanagerStats struct {
	Name      string    `json:"name"`
	Posts     int       `json:"posts"`
	Errors    int       `json:"errors"`
	Last      time.Time `json:"last,omitzero"`
	LastError string    `json:"last_error,omitempty"`
}

// lastPost is an Alertmanager's last post, as the notifier reported it.
type lastPost struct {
	at  time.Time
	err string
}

// setupOf describes where Detective reads from: each endpoint's name and host, the paths and credentials left out.
func setupOf(cfg *config.Config, eps *conn.Endpoints) Setup {
	s := Setup{
		Lag: time.Duration(cfg.Detect.Lag).String(), MinSeverity: string(cfg.Notify.Alertmanager.MinSeverity),
		MaxPerDay: cfg.Notify.Alertmanager.MaxPerDay, Sources: []SourceInfo{},
	}
	for _, ep := range eps.All() {
		s.Sources = append(s.Sources, SourceInfo{Name: ep.Name, Host: ep.Base.Host, Via: ep.Via})
	}
	if l := cfg.LLM; l != nil {
		s.Model, s.ClassifyModel = l.Model, l.ClassifyModel
	}
	return s
}

// signalSource is where a signal's query runs: logs for LogQL, metrics otherwise.
func signalSource(s config.Signal) string {
	if s.LogQL != "" {
		return "logs"
	}
	return "metrics"
}

// metricsByName reads Detective's registry: each metric's series, by name.
func (r *Runner) metricsByName() map[string][]*dto.Metric {
	out := map[string][]*dto.Metric{}
	if r.reg == nil {
		return out
	}
	mfs, err := r.reg.Gather()
	if err != nil {
		r.log.Debug("stats: can't read the metrics", "err", err)
	}
	for _, mf := range mfs {
		out[mf.GetName()] = mf.GetMetric()
	}
	return out
}

// labelOf is the value of label name on m.
func labelOf(m *dto.Metric, name string) string {
	for _, l := range m.GetLabel() {
		if l.GetName() == name {
			return l.GetValue()
		}
	}
	return ""
}

// value is a counter's or gauge's value.
func value(m *dto.Metric) float64 { return m.GetCounter().GetValue() + m.GetGauge().GetValue() }

// sumBy adds up a metric's series by one label, those matching match only.
func sumBy(ms []*dto.Metric, label string, match map[string]string) map[string]int {
	out := map[string]int{}
	for _, m := range ms {
		ok := true
		for k, v := range match {
			ok = ok && labelOf(m, k) == v
		}
		if ok {
			out[labelOf(m, label)] += int(value(m))
		}
	}
	return out
}

func total(ms []*dto.Metric) float64 {
	var t float64
	for _, m := range ms {
		t += value(m)
	}
	return t
}

// stats builds the Status page's stats at now, from the loop's own state and its metrics. Only the loop calls it.
func (r *Runner) stats(now time.Time, signals []detect.SignalStat) Stats {
	ms := r.metricsByName()
	st := Stats{
		Setup:  r.setupInfo,
		Logged: sumBy(ms["detective_logged_lines_total"], "level", nil),
		Start: StartStats{
			Seconds:   total(ms["detective_start_seconds"]),
			Restored:  sumBy(ms["detective_start_history"], "how", nil)["restored"],
			ReadWhole: sumBy(ms["detective_start_history"], "how", nil)["read_whole"],
		},
	}

	evals := sumBy(ms["detective_evaluations_total"], "result", nil)
	st.Evaluation = EvaluationStats{
		Seconds: total(ms["detective_last_evaluation_duration_seconds"]), OK: evals["ok"], Failed: evals["error"],
		ReadErrors: int(total(ms["detective_evaluation_errors_total"])), Queries: []BackendStats{},
	}
	// A backend or purpose that made no request yet isn't listed, though its counters are there at 0 from the start,
	// as one that isn't configured never makes any.
	for _, b := range slices.Sorted(maps.Keys(sumBy(ms["detective_queries_total"], "backend", nil))) {
		res := sumBy(ms["detective_queries_total"], "result", map[string]string{"backend": b})
		if res["ok"]+res["error"] > 0 {
			st.Evaluation.Queries = append(st.Evaluation.Queries, BackendStats{Backend: b, OK: res["ok"], Errors: res["error"]})
		}
	}

	active := map[string]int{}
	for _, s := range r.engine.Active() {
		active[s.Name]++
	}
	measured := map[string]detect.SignalStat{}
	for _, s := range signals {
		measured[s.Name] = s
	}
	st.Signals = []SignalStats{}
	for _, name := range r.engine.Names() {
		info := r.signalInfo[name]
		m := measured[name]
		st.Signals = append(st.Signals, SignalStats{
			Name: name, Detectors: info.Detectors, Source: signalSource(info), Series: m.Series, Seconds: m.Took.Seconds(),
			Active: active[name],
		})
	}

	st.Scopes = []ScopeStats{}
	if r.intake != nil {
		last := r.intake.LastRead()
		lines := sumBy(ms["detective_log_lines_read_total"], "scope", nil)
		ok := sumBy(ms["detective_log_reads_total"], "scope", map[string]string{"result": "ok"})
		failed := sumBy(ms["detective_log_reads_total"], "scope", map[string]string{"result": "error"})
		cut := sumBy(ms["detective_log_reads_truncated_total"], "scope", nil)
		created := sumBy(ms["detective_log_templates_created_total"], "scope", nil)
		for _, sc := range r.cfg.Scopes {
			s := ScopeStats{
				Name: sc.Name, Lines: lines[sc.Name], Reads: ok[sc.Name] + failed[sc.Name], ReadsFailed: failed[sc.Name],
				Truncated: cut[sc.Name], Templates: created[sc.Name], LastRead: last[sc.Name],
			}
			if !s.LastRead.IsZero() {
				s.Lag = max(0, now.Sub(s.LastRead).Seconds())
			}
			st.Scopes = append(st.Scopes, s)
		}
		st.Templates = TemplateStats{
			Known: r.intake.Templates(), Waiting: r.intake.Waiting(), OldestWait: r.intake.OldestWaiting(now).Seconds(),
			Classified: sumBy(ms["detective_templates_classified_total"], "class", nil),
			FellBack:   int(total(ms["detective_templates_fell_back_total"])),
		}
	}

	st.Triage = TriageStats{Last: r.lastTriage, Judgements: sumBy(ms["detective_judgements_total"], "verdict", nil)}
	for _, p := range r.pending {
		st.Triage.Waiting++
		if p.inflight {
			st.Triage.Judging++
		}
		if st.Triage.Oldest.IsZero() || p.first.Before(st.Triage.Oldest) {
			st.Triage.Oldest = p.first
		}
	}

	requests := ms["detective_llm_requests_total"]
	st.LLM = LLMStats{Purposes: []PurposeStats{}, Errors: sumBy(ms["detective_llm_errors_total"], "class", nil), Unpriced: []string{}}
	if l := r.cfg.LLM; l != nil {
		st.LLM.Currency, st.LLM.Priced = l.Currency, len(l.Prices) > 0
		unpriced := sumBy(ms["detective_llm_unpriced_requests_total"], "purpose", nil)
		for _, m := range l.Models() {
			n := 0
			for _, p := range []string{"triage", "rejudge", "classify"} {
				if purposeModel(l, p) == m {
					n += unpriced[p]
				}
			}
			if n > 0 {
				st.LLM.Unpriced = append(st.LLM.Unpriced, m)
			}
		}
	}
	costs := map[string]float64{}
	for _, m := range ms["detective_llm_cost_total"] {
		costs[labelOf(m, "purpose")] += m.GetCounter().GetValue()
	}
	for _, p := range slices.Sorted(maps.Keys(sumBy(requests, "purpose", nil))) {
		res := sumBy(requests, "result", map[string]string{"purpose": p})
		if res["ok"]+res["error"] == 0 {
			continue
		}
		st.LLM.Purposes = append(st.LLM.Purposes, PurposeStats{
			Purpose: p, OK: res["ok"], Errors: res["error"],
			Retries:      sumBy(ms["detective_llm_retries_total"], "purpose", nil)[p],
			Tokens:       sumBy(ms["detective_llm_tokens_total"], "purpose", nil)[p],
			PromptTokens: sumBy(ms["detective_llm_tokens_total"], "purpose", map[string]string{"kind": "prompt"})[p],
			CachedTokens: sumBy(ms["detective_llm_cached_tokens_total"], "purpose", nil)[p],
			Cost:         costs[p],
		})
	}
	var waited float64
	for _, m := range ms["detective_llm_pacing_wait_seconds"] {
		waited += m.GetHistogram().GetSampleSum()
		st.LLM.Paced += int(min(m.GetHistogram().GetSampleCount(), math.MaxInt32))
	}
	if st.LLM.Paced > 0 {
		st.LLM.PacingWait = waited / float64(st.LLM.Paced)
	}

	sends := sumBy(ms["detective_notifications_total"], "result", nil)
	st.Delivery = DeliveryStats{
		Sent: sends["ok"], Failed: sends["error"], Unsent: len(r.unsent),
		Decisions: sumBy(ms["detective_notify_decisions_total"], "decision", nil),
		Written:   sumBy(ms["detective_annotations_written_total"], "op", nil), Alertmanagers: []AlertmanagerStats{},
		AnnotationErrors: int(total(ms["detective_annotation_errors_total"])), Annotations: r.annotationsState(),
	}
	for _, t := range r.notifiedOn {
		if now.Sub(t) <= 24*time.Hour {
			st.Delivery.LastDay++
		}
	}
	st.Delivery.Firing = []FiringAlert{}
	for _, f := range r.findings {
		if !f.Firing() {
			continue
		}
		since := f.AlertStart
		if since.IsZero() {
			since = f.Start // notified before its alert's start was kept
		}
		st.Delivery.Firing = append(st.Delivery.Firing, FiringAlert{Finding: f.Short(), Severity: f.AlertSeverity(), Since: since, Shadow: !f.Notified})
	}
	slices.SortFunc(st.Delivery.Firing, func(a, b FiringAlert) int {
		return cmp.Or(a.Since.Compare(b.Since), cmp.Compare(a.Finding, b.Finding))
	})
	posts := ms["detective_alertmanager_posts_total"]
	for _, name := range slices.Sorted(maps.Keys(sumBy(posts, "alertmanager", nil))) {
		res := sumBy(posts, "result", map[string]string{"alertmanager": name})
		a := AlertmanagerStats{Name: name, Posts: res["ok"] + res["error"], Errors: res["error"]}
		if p, ok := r.amPosts[name]; ok {
			a.Last, a.LastError = p.at, p.err
		}
		st.Delivery.Alertmanagers = append(st.Delivery.Alertmanagers, a)
	}
	slices.SortFunc(st.Delivery.Alertmanagers, func(a, b AlertmanagerStats) int { return cmp.Compare(a.Name, b.Name) })
	st.MetricML = r.metricml.stats()
	st.Alerts = r.alertsStats(now)
	return st
}

// annotationsState is the status's annotations line, read under its lock.
func (r *Runner) annotationsState() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status.Annotations
}

// purposeModel is the model purpose's requests go to: classify_model for classify, when it's set; model otherwise.
func purposeModel(l *config.LLM, purpose string) string {
	if purpose == "classify" && l.ClassifyModel != "" {
		return l.ClassifyModel
	}
	return l.Model
}
