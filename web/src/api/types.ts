// The API's responses, written by hand to match the Go types. The golden files in internal/webapi/testdata are real
// responses, and the tests load them, so a change on either side fails a test until the other side matches.

export type Severity = 'critical' | 'warning' | 'info'
export type VerdictName = 'anomaly' | 'expected' | 'inconclusive' | 'untriaged'
export type Confidence = 'high' | 'medium' | 'low'
export type Feedback = 'useful' | 'noise' | 'wrong-cause'

/** The alert of an open finding that fires, or in shadow mode would, on the Status page. */
export interface FiringAlert {
  finding: string
  severity: Severity
  since: string
  shadow?: boolean
}

/**
 * Why a finding's alert was resolved while the finding went on: a judgement again didn't notify (rejudged); the check
 * of an alert that had fired notify.alertmanager.rejudge_after since the judgement before didn't notify (rechecked); a
 * person marked it noise, or a judgement again wasn't more severe than the one they marked (noise).
 */
export type AlertEndReason = 'rejudged' | 'rechecked' | 'noise'

export interface Cause {
  text: string
  evidence: string[] | null
  quotes: string[] | null
}

export interface Verdict {
  verdict: VerdictName
  severity: Severity
  confidence: Confidence
  title: string
  summary: string
  causes: Cause[] | null
  next_checks: string[] | null
  /** What's behind each alert among the candidate's signals, sent beside it; missing without alerts. */
  alerts?: AlertNote[]
}

/** What a judgement says is behind one alert from the people's own rules. */
export interface AlertNote {
  /** The alert's alertname. */
  alert: string
  text: string
}

export interface Finding {
  id: string
  short_id: string
  fingerprint: string
  start: string
  /** Missing while the finding is open. */
  end?: string
  /** The primary signal's entity labels. */
  entity: Record<string, string>
  verdict: Verdict
  model: string
  prompt: string
  /** What the verifier changed or dropped. */
  problems?: string[]
  notified?: boolean
  feedback?: Feedback
  feedback_note?: string
  feedback_at?: string
  /** Whether it qualifies for Alertmanager, shadow mode and the daily cap aside; never while suppressed. */
  would_notify: boolean
  /** The quiet suppression rule that kept it from notifying, if any. */
  suppressed?: Suppression
  /** Its candidate's detectors and signal names, each once: in the findings list only, while the candidate exists. */
  detectors?: string[]
  signal_names?: string[]
  /** The triage's trace, when Detective's tracing is on. */
  trace_id?: string
  /**
   * Which judgement of the candidate this is: 1 for its first triage, one more each time it was judged again because
   * signals joined it. Missing on findings from before judging again existed, which means 1.
   */
  judgement?: number
  /** When this judgement was made; missing on findings from before judging again existed. */
  judged_at?: string
  /** The IDs of the signals this judgement saw. */
  signals?: string[]
  /** The IDs of those that joined after the judgement before. */
  added?: string[]
  /**
   * Set when this judgement checked an alert that had fired notify.alertmanager.rejudge_after since the judgement
   * before, rather than one that signals joining brought; rechecks counts those among the candidate's judgements.
   */
  recheck?: boolean
  rechecks?: number
  /**
   * The verdict the finding's alert carries: that of the judgement that last notified, or moved the alert to its
   * severity. Missing on findings that notified at their first judgement before it was kept for every alert.
   */
  alerted?: Verdict
  /**
   * When its alert last went out as new; in shadow mode, when it would have. Missing when it never notified, and on
   * findings from before it was kept.
   */
  alert_start?: string
  /** When its alert was resolved while the finding went on (in shadow mode, would have been), and why. */
  alert_end?: string
  alert_end_reason?: AlertEndReason
  /**
   * The severity of its alert when a person marked the finding noise, and the judgement they marked: from then, the
   * candidate notifies only when judged more severe.
   */
  noise_severity?: Severity
  noise_judgement?: number
  /**
   * When notify.alertmanager.max_per_day held its notification back: while it's held back, and after, for the alert
   * sent late once the cap had room.
   */
  held_back?: string
  /** What was sent beside the alerts that joined its candidate, one for each alert rule. */
  enrichments?: Enrichment[]
}

/**
 * The judgement sent beside the alerts of one rule that joined a finding's candidate, as a DetectiveEnrichment alert
 * with the labels they share.
 */
export interface Enrichment {
  /** The rule's alertname. */
  alert: string
  /** The labels its alerts on the candidate share, but alertname and severity. */
  labels: Record<string, string>
  /** Their signals' IDs. */
  signals: string[]
  start: string
  /** When the last of them ended; missing while any fires. */
  end?: string
  /** The judgement it carries; before, when that judgement was made before the alerts joined. */
  judgement: number
  before?: boolean
  /** sent; shadow (kept, not sent); daily_cap (not sent: over the cap); unsent (Alertmanager didn't take it). */
  status: 'sent' | 'shadow' | 'daily_cap' | 'unsent'
  sent_at?: string
}

export interface Ref {
  label?: string
  value?: string
}

export interface Entity {
  scope: Ref
  group: Ref
  workload: Ref
}

export interface Signal {
  id: string
  detector: string
  name: string
  entity: Entity
  labels?: Record<string, string> | null
  start: string
  end?: string
  value: number
  baseline: number
  score: number
  summary: string
  critical?: boolean
  query?: string
  source?: string
  examples?: string[]
  host_wide?: boolean
  /** The signal only joins others' candidates, as evidence, and never opens or keeps one open. */
  join_only?: boolean
  /** A learned model's signal's series, worst first. */
  series?: SeriesNote[]
}

/** One series behind a learned model's signal: its query, which check found it unusual, and its usual range. */
export interface SeriesNote {
  /** The series' key in the learned models, for its page. */
  key?: string
  /** The series as it's modelled, in PromQL: data from the stack, shown as text only. */
  query: string
  kind: string
  /** Whether it moved unlike its models have seen, and whether its value is outside their range. */
  shape: boolean
  level: boolean
  value: number
  lo: number
  hi: number
  since: string
  /** Its newest values when the note was made, oldest first: up to an hour of them. */
  values?: number[]
}

export interface Change {
  at: string
  kind: string
  name: string
  entity: Entity
  labels: Record<string, string> | null
  detail: string
}

export interface Candidate {
  id: string
  fingerprint: string
  start: string
  end?: string
  last_active: string
  signals: Signal[]
  changes?: Change[]
  recurrence?: string[]
  critical?: boolean
  title: string
  /** The suppression rule holding it back, if any. */
  suppressed?: Suppression
  /** Set when its finding has had all the judgements it gets: from then on only its own signals join it, and
   * anything else that links to it opens a candidate of its own. */
  sealed?: boolean
  /** Set when its finding has notified, or would have in shadow mode: it's never folded into another candidate, which
   * would end its alert; candidates linked with it are folded into it instead. */
  notified?: boolean
  /** What the trial rule for ordinary bursts would do with it, with detect.ordinary_bursts on. */
  ordinary?: Ordinary
}

/** What the trial rule for ordinary bursts would do with a candidate a burst opened; it changes nothing. */
export interface Ordinary {
  from: string
  /** It would hold the candidate back from triage, so far or to its end. */
  held: boolean
  /** When it would have triaged the candidate after all, having held it back at first. */
  released?: string
  why: string
}

export interface Evidence {
  id: string
  kind: string
  title: string
  text: string
  untrusted?: boolean
}

export interface ToolCall {
  id: string
  type: string
  function: { name: string; arguments: string }
}

export interface Message {
  role: 'system' | 'user' | 'assistant' | 'tool'
  content: string
  tool_calls?: ToolCall[]
  tool_call_id?: string
  reasoning_content?: string
  reasoning?: string
}

/**
 * What a judgement's LLM requests cost: CachedTokens of the prompt came from the provider's cache, ReasoningTokens of
 * the completion were reasoning; Cost, in Currency, from CostFrom: the configured prices or the provider's report.
 * Unpriced requests had neither.
 */
export interface Usage {
  Requests: number
  Retries: number
  PromptTokens: number
  CompletionTokens: number
  CachedTokens?: number
  ReasoningTokens?: number
  Cost?: number
  Currency?: string
  CostFrom?: 'prices' | 'provider'
  Unpriced?: number
}

export interface Case {
  candidate: string
  model: string
  prompt: string
  pack: { candidate: string; items: Evidence[] } | null
  transcript: Message[] | null
  answer?: Verdict
  verdict?: Verdict
  problems?: string[]
  tool_calls: number
  usage: Usage
  error?: string
}

/** A link into Grafana, built by Detective from the configuration and a signal: never from the LLM's text. */
export interface Link {
  /** query: the signal's query, narrowed to its series; logs: its entity's log streams. */
  name: 'query' | 'logs'
  url: string
}

export interface Links {
  /** Each signal's links, in the candidate's order. */
  signals: Link[][]
  /** The triage's trace, when there's a Tempo datasource for links. */
  trace?: string
}

export interface Detail {
  finding: Finding
  case: Case | null
  candidate?: Candidate
  /** The finding's earlier judgements, oldest first, each with the feedback it got; empty when it was judged once. */
  earlier: Finding[]
  /** Earlier findings for the same problem (the same signal on the same thing, by any detector), newest first. */
  past: Finding[]
  /** Missing when Detective has no Grafana configured. */
  links?: Links
}

/**
 * Whether a candidate was triaged: done (it has a finding), waiting (young enough that triage may still come),
 * missed (older than triage is tried for, without a finding), off (no LLM configured) or suppressed (a skip_triage
 * suppression rule holds it back).
 */
export type TriageState = 'done' | 'waiting' | 'missed' | 'off' | 'suppressed'

/**
 * A suppression rule from the configuration holding a candidate back: quiet, judged but never notifying, or
 * skip_triage, not judged at all. Its name and reason are the configuration's.
 */
export interface Suppression {
  rule: string
  action: 'quiet' | 'skip_triage'
  reason: string
}

/** A candidate as lists show it. */
export interface CandidateItem {
  id: string
  short_id: string
  fingerprint: string
  start: string
  /** Missing while the candidate is open. */
  end?: string
  last_active: string
  title: string
  critical?: boolean
  /** The primary signal's entity labels. */
  entity: Record<string, string>
  signals: number
  /** The signals' detectors, each once. */
  detectors: string[]
  triage: TriageState
  /** Set when triage is done. */
  finding?: Finding
  /** The suppression rule holding it back, if any. */
  suppressed?: Suppression
}

export interface CandidateDetail {
  candidate: Candidate
  short_id: string
  /** The primary signal's entity labels. */
  entity: Record<string, string>
  triage: TriageState
  finding?: Finding
  /** Missing when Detective has no Grafana configured. */
  links?: Links
}

export interface Settings {
  version: string
  timezone: string
  /** Whether an LLM judges candidates; without one, candidates get no findings. */
  triage: boolean
  shadow: boolean
  min_severity: Severity
  max_per_day: number
  feedbacks: Feedback[]
  /** Where links into Grafana open; missing without Grafana. */
  grafana?: { url: string; org_id: number }
  /** Opens Detective's own dashboard in Grafana, when Grafana has it. */
  dashboard_url?: string
  /** Whether the learned models are on, so their displays (/showcase) have something to show. */
  metricml: boolean
}

/** Logging levels by name: one for everything and some for single components. */
export interface LogLevels {
  level: string
  components: Record<string, string>
  /** How long a change lasts, such as "1h". Requests only. */
  for?: string
}

export interface LogState {
  configured: LogLevels
  effective: LogLevels
  /** When a change made at runtime reverts; missing when there's none. */
  until?: string
  levels: string[]
  components: string[]
  max_for: string
}

export interface Status {
  version: string
  started: string
  phase: string
  interval?: string
  last_evaluation?: string
  evaluated_up_to?: string
  last_errors?: string[]
  signals: string[] | null
  /** failed: the check for the signal's metric failed, rather than finding no series. */
  skipped?: { name: string; reason: string; failed?: boolean }[]
  scopes?: string[]
  templates: number
  unclassified_templates: number
  active_signals: number
  open_candidates: number
  annotations: string
  /** What's wrong now, worst first; absent when all is well, or before the first evaluation. */
  problems?: Problem[]
  /** The runner's numbers as of the last evaluation; missing before it, and under detective serve. */
  stats?: RunnerStats
}

/** The runner's numbers: how it's set up, and what it counted since it started, as /metrics has them. */
export interface RunnerStats {
  setup: {
    /** Each backend's name and host, and what it's reached through; no paths or credentials. */
    sources: { name: string; host: string; via?: string }[]
    lag: string
    model?: string
    classify_model?: string
    prompt?: string
    min_severity: string
    max_per_day: number
  }
  start: { seconds: number; restored: number; read_whole: number }
  evaluation: {
    /** How long the last evaluation took. */
    seconds: number
    ok: number
    failed: number
    read_errors: number
    queries: { backend: string; ok: number; errors: number }[]
  }
  signals: {
    name: string
    detectors: string[] | null
    source: 'metrics' | 'logs'
    series: number
    seconds: number
    active: number
  }[]
  scopes: {
    name: string
    lines: number
    reads: number
    reads_failed: number
    truncated: number
    templates_created: number
    last_read?: string
    /** Seconds from the end of the last good read to now. */
    lag: number
  }[]
  templates: {
    known: number
    waiting: number
    oldest_wait: number
    classified: Record<string, number> | null
    fell_back: number
  }
  triage: {
    waiting: number
    judging: number
    oldest?: string
    last?: {
      at: string
      seconds: number
      short_id: string
      verdict: string
      severity: string
      error?: string
    }
    judgements: Record<string, number> | null
  }
  llm: {
    /** Tokens are prompt and completion; cached_tokens, the prompt's from the provider's cache; cost, in currency. */
    purposes: {
      purpose: string
      ok: number
      errors: number
      retries: number
      tokens: number
      prompt_tokens: number
      cached_tokens: number
      cost: number
    }[]
    errors: Record<string, number> | null
    /** The mean wait for requests_per_minute, in seconds, over paced attempts. */
    pacing_wait: number
    paced: number
    /** llm.currency, the unit of the purposes' cost. */
    currency?: string
    /** Whether llm.prices prices any model. */
    priced: boolean
    /** The models whose requests had no cost: no price in llm.prices, and none reported. */
    unpriced: string[]
  }
  delivery: {
    sent: number
    failed: number
    unsent: number
    /** Notifications in the last 24 hours, which max_per_day caps. */
    last_day: number
    decisions: Record<string, number> | null
    alertmanagers: { name: string; posts: number; errors: number; last?: string; last_error?: string }[]
    /**
     * The alerts of the open findings that fire, or in shadow mode would, the longest firing first: each finding's
     * short ID, the alert's severity and since when. No titles: the status carries no text the LLM wrote.
     */
    firing: FiringAlert[]
    annotations: string
    annotations_written: Record<string, number> | null
    annotation_errors: number
  }
  /** Lines Detective logged since it started, by level. */
  logged: Record<string, number> | null
  /** The learned models, with metricml.enabled. */
  metricml?: MetricMLStats
  /** The alerts from Alertmanager's webhook, with alerts.enabled. */
  alerts?: AlertsStats
}

/** The alerts from Alertmanager's webhook: how many fire now, and the enrichments sent over the last 24 hours. */
export interface AlertsStats {
  firing: number
  enrichments: number
  /** alerts.enrichment.max_per_day; 0 is no cap. */
  enrichments_max: number
}

/** The learned models now, for the Status page. */
export interface MetricMLStats {
  /** When the models were set up. */
  started: string
  /** Series whose models the start restored from the store, and those it put back where they stood at the last stop. */
  restored: number
  resumed: number
  series: number
  models: number
  anomalous: number
  /** Signals open now, by tier: join and open. */
  open: Record<'join' | 'open', number>
  /** Signals since the start: join, open (promoted), and those held back from promotion: capped (by cap_per_day; 0
   * is no cap), habitual (as their family's habitual on its entity), join_only (their family in metricml.join_only)
   * and change (begun just after a change on their entity). */
  raised: Record<'join' | 'open' | 'capped' | 'habitual' | 'join_only' | 'change', number>
  cap_per_day: number
  /** metricml.habitual_days (0: off), and the families habitual now, each on its entity. */
  habitual_days: number
  habitual_families: number
  /** Closed candidates their signals took part in since the start, by role: alone, led or joined. */
  candidates: Record<'alone' | 'led' | 'joined', number>
  /** How long the models took at the last evaluation, reads included. */
  seconds: number
  /** When a checkpoint last went through, and the series' states saved since the start. */
  saved_at?: string
  saved: number
  /** The reads of new series' history, with metricml.backfill. */
  backfill?: BackfillStats
}

/**
 * The backfill now: the series waiting, since when the one that has waited longest has, and how long reading them
 * should take; since the start, the
 * series found in the metrics store, those found with nothing to learn from (such as NaN throughout), those not found
 * and those whose read failed; and the last failure, while the reads fail.
 */
export interface BackfillStats {
  waiting: number
  oldest?: string
  /** How long reading the series waiting should take at the pace set. */
  remaining_seconds: number
  found: number
  empty: number
  not_found: number
  failed: number
  error?: string
}

/**
 * What the store holds: the database server's version, the database's size and each table's, with their rows; and
 * the candidates each signal took part in over its last days.
 */
export interface StoreInfo {
  server: string
  database_bytes: number
  bytes: Record<string, number>
  rows: Record<string, number>
  snapshots: Record<string, number>
  days: number
  signals: NoiseSource[]
}

/** Something wrong with Detective now: what, with what to do, since when, and the metric to graph. */
export interface Problem {
  kind:
    | 'stalled'
    | 'store_failing'
    | 'reads_failing'
    | 'llm_failing'
    | 'llm_spend_limit'
    | 'triage_behind'
    | 'notifications_unsent'
    | 'annotations_unwritten'
    | 'annotations_off'
    | 'classification_behind'
    | 'signal_skipped'
    | 'plain_credential'
    | 'metricml_slow'
    | 'metricml_push_silent'
    | 'metricml_backfill_failing'
    | 'metricml_backfill_behind'
    | 'memory_high'
    | 'traces_off'
  text: string
  since?: string
  metric?: string
}

/** Findings counted by the feedback people gave them; none counts those without. */
export type FeedbackCounts = Record<Feedback | 'none', number>

/** A median and a 90th percentile, of count values. */
export interface Spread {
  median: number
  p90: number
  count: number
}

/** One day of an overview's period, in the configured time zone. */
export interface OverviewDay {
  /** YYYY-MM-DD. */
  day: string
  /** Findings by verdict: anomaly, expected, and inconclusive, which includes untriaged. */
  verdicts: Record<'anomaly' | 'expected' | 'inconclusive', number>
  would_notify: number
  notified: number
  /** Signals that started, by detector. */
  signals: Record<string, number>
  /** Candidates that started, and those that had happened before at about the same time of day. */
  candidates: number
  recurring: number
  /** Tokens the LLM used on the judgements made that day, and what they cost. */
  tokens: number
  cost: number
}

/** How one triage prompt version did on the period's findings it judged last. */
export interface PromptStats {
  prompt: string
  findings: number
  would_notify: number
  /** A day while it was the version in use: from its first finding to the next version's. */
  would_notify_per_day: number
  feedback: FeedbackCounts
  tokens: Spread
  /** What a triage cost, over those with a cost. */
  cost: Spread
  tool_calls: Spread
  /** Seconds from a candidate opening to its first verdict. */
  time_to_verdict: Spread
  causes_kept: number
  causes_dropped: number
}

/** A signal, or an entity, and the period's candidates it took part in. */
export interface NoiseSource {
  /** The signal's name, or the entity's labels as name=value pairs. */
  name: string
  /** An entity's labels; missing for a signal. */
  entity?: Record<string, string>
  candidates: number
  findings: number
  would_notify: number
  feedback: FeedbackCounts
}

/** The same problem found again and again; the title and ID are its latest finding's. The title is LLM text. */
export interface RecurringProblem {
  fingerprint: string
  title: string
  short_id: string
  last: string
  findings: number
  would_notify: number
  feedback: FeedbackCounts
}

/** What Detective found over a period, and how well it judged it. */
export interface Overview {
  from: string
  to: string
  /** The period's length in days, at least one. */
  days: number
  prompt?: string
  /** Every prompt version the store's findings were judged with, oldest first. */
  prompts: { prompt: string; findings: number }[]
  totals: {
    signals: number
    candidates: number
    findings: number
    /** Findings the LLM judged; the others are untriaged. */
    judged: number
    anomalies: number
    /** Shadow mode and the daily cap aside. */
    would_notify: number
    notified: number
    reviewed: number
    would_notify_reviewed: number
    would_notify_useful: number
    to_review: number
  }
  daily: OverviewDay[]
  feedback: {
    all: FeedbackCounts
    would_notify: FeedbackCounts
    by_verdict: Partial<Record<'anomaly' | 'expected' | 'inconclusive', FeedbackCounts>>
    by_severity: Partial<Record<Severity, FeedbackCounts>>
  }
  by_prompt: PromptStats[]
  noise: { signals: NoiseSource[]; entities: NoiseSource[]; problems: RecurringProblem[] }
  triage: {
    time_to_verdict: Spread
    tokens: Spread
    /** What a triage cost, over those with a cost. */
    cost: Spread
    tool_calls: Spread
    requests: number
    total_tokens: number
    total_cost: number
    /** Judgements made again after signals joined, and those that switched whether the finding notifies. */
    again: number
    to_notify: number
    to_quiet: number
    verifier: { causes_kept: number; causes_dropped: number; citations_added: number; severity_lowered: number }
  }
  /** What the learned models added, with metricml on or their signals in the period's candidates. */
  metricml?: MetricMLValue
  /** What triage cost this calendar month, whatever the period, when any judgement has a cost. */
  spend?: Spend
}

/**
 * What the LLM's judgements cost this month so far, and the whole month at the last 7 days' rate, in currency.
 * Classification isn't in it: a few percent at most. unpriced counts the month's judgements without a cost.
 */
export interface Spend {
  currency?: string
  month_so_far: number
  month: number
  unpriced: number
}

/** Candidates, their findings, the anomalies and those that would notify among them, and the findings' feedback. */
export interface Involvement {
  candidates: number
  findings: number
  anomalies: number
  would_notify: number
  feedback: FeedbackCounts
}

/**
 * What the learned models added over the period: the candidates that started in it by the part their signals played
 * (alone: the only signals; led: one of theirs opened it and others joined; joined: they joined another detector's),
 * those without them to compare, and their signals in those candidates, with the promoted among them.
 */
export interface MetricMLValue {
  alone: Involvement
  led: Involvement
  joined: Involvement
  without: Involvement
  signals: number
  promoted: number
}

/** The learned models' LED wall: the layout, when the one asked for isn't current, and a frame of every series. */
export interface WallView {
  layout?: WallLayout
  frame: WallFrame
}

/** Every series' place on the wall: by group, the series with one value of the label grouped by, then by job,
 * family and series. A pixel's index is its place in that order. */
export interface WallLayout {
  version: number
  /** The label the groups are its values of; "" when the wall isn't grouped, as one group. */
  group_by: string
  /** The entities the families' series are on, which they refer to by index. */
  entities: string[]
  /** The groups shown, each a block on the wall; "" is the series without the label. */
  groups: WallGroup[]
  /** Every value of group_by with its series, shown or not, most series first, to choose which to show; "" is the
   * series without the label. None when the wall isn't grouped. */
  values: WallValue[]
  /** The labels the wall can be grouped by besides job: those most series carry, with few enough values. */
  labels: WallValue[]
}

export interface WallGroup {
  name: string
  families: WallFamily[]
}

export interface WallFamily {
  job: string
  name: string
  kind: string
  /** Each series' entity, an index into the layout's entities, in pixel order. */
  entities: number[]
}

/** A label's value, or a label, and its series. Values come from the stack: shown as text only. */
export interface WallValue {
  value: string
  series: number
}

/** How a viewer lays the wall out: in groups by a label's values, job's when group is unset, one block when it's
 * noGrouping; and the groups shown, every one when only is unset, "" for the series without the label. */
export interface WallDisplay {
  group?: string
  only?: string[]
}

export interface WallFrame {
  at: string
  layout: number
  /** One byte a series, base64: the low 4 bits its state (wallStates), the high 4 bits how far beyond its bar. */
  pixels: string
  signals: WallSignal[]
  /** The running numbers; scored counts the samples scored since the start, for a rate. */
  ticker: { series: number; models: number; lit: number; anomalous: number; scored: number }
}

/** The live displays' stream's changes to the wall's frame since the last frame or changes: pairs of a pixel's index
 * and its new byte; the signals and ticker are the frame's. */
export interface PixelsEvent {
  at: string
  layout: number
  changes: number[]
  signals: WallSignal[]
  ticker: WallFrame['ticker']
}

/** An open metricml signal, outlining its group's block; open when it was promoted to open a candidate. */
export interface WallSignal {
  group: string
  job: string
  family: string
  entity: string
  open: boolean
}

/** The series a viewer put before the jury: by its pixel in a layout, as clicked, and by its key once the jury has
 * answered, which holds when new series lay the wall out again. */
export interface JuryPin {
  layout: number
  pixel: number
  key?: string
}

/** One series' models at work on its newest sample. */
/** One of the labels that tell a series from the other series of its family on its entity, such as a sensor's name:
 * data from the stack, shown as text only. */
export interface NameLabel {
  label: string
  value: string
}

/** The series at one of the wall's pixels, for its hover card: what the layout doesn't say. */
export interface PixelView {
  layout: number
  pixel: number
  key: string
  family: string
  entity: string
  name?: NameLabel[]
}

export interface JuryView {
  pixel: number
  layout: number
  /** How it was chosen: pinned; newest, the autopilot's pick of the series the newest samples lit; hottest, its pick
   * of all the lit series, when the one it showed went calm; or tour (a calm one, in turn). */
  why: 'pinned' | 'newest' | 'hottest' | 'tour'
  key: string
  /** The series' labels from the metrics store: data from the stack, shown as text only. */
  labels: Record<string, string>
  /** The labels that tell it from the other series of its family on its entity; none when it's alone. */
  name?: NameLabel[]
  family: string
  entity: string
  kind: string
  at: string
  value: number
  /** The ring, oldest first, and how many models it holds when full. */
  models: JuryModel[]
  seats: number
  /** Whether the models span enough time for the level check to count. */
  level_on: boolean
  verdict: { kmeans: boolean; level: boolean; voters: number; agree: number; level_agree: number }
  /** Its values over its training window, oldest first, which the models' ranges are drawn against. */
  values: { t: string; x: number }[]
  /** The newest model's range. */
  band: [number, number]
  /** The newest scored samples' bits, oldest first: c calm, k k-means, l level, b both. */
  tape: string
  anomalous: boolean
  since?: string
}

/** One model's vote: its distance against its bar (1 is the bar), unless it abstains; the value against its range. */
export interface JuryModel {
  from: string
  to: string
  abstains: boolean
  ratio: number
  level: number
  lo: number
  hi: number
  /** The range with the margin the level check allows: a value counts as outside the range only at or beyond these. */
  tol_lo: number
  tol_hi: number
}

/** The learned models at a glance: totals, series by state and kind, every family, the series anomalous now. */
export interface MetricMLOverview {
  at: string
  totals: MetricMLTotals
  /** Series by their state now: warming, constant, calm, stale, kmeans, level, both. */
  states: Record<string, number>
  /** Series by how they're modelled: gauge, rate, mean, age. */
  kinds: Record<string, number>
  families: FamilyRow[]
  /** Furthest beyond their bar first; anomalous_more is how many more there are. */
  anomalous: AnomalousRow[]
  anomalous_more: number
  /** The models' own numbers, a point an evaluation, over the last day. */
  history: HistoryPoint[]
  /** Each job and family whose signals took part in candidates over the last recent_days days, most first. */
  recent_days: number
  recent: FamilyRecent[]
}

/** The candidates one job and family's signals took part in, their findings, and the feedback those got. */
export interface FamilyRecent {
  job: string
  family: string
  candidates: number
  findings: number
  would_notify: number
  feedback: FeedbackCounts
}

export interface MetricMLTotals {
  series: number
  skipped: number
  scored: number
  kmeans: number
  level: number
  anomalous: number
  lit: number
  retyped: number
  reverted: number
  trained: number
  kept_old: number
  too_few: number
  absorbed: number
  models: number
}

/** A job's family: its series, how many are scored and anomalous now, and how often they set bits, lately (the
 * newest samples, up to 64 a series) and since the start. */
export interface FamilyRow {
  job: string
  family: string
  kind: string
  series: number
  scored: number
  anomalous: number
  recent: number
  recent_kmeans: number
  recent_level: number
  samples: number
  kmeans: number
  level: number
}

export interface AnomalousRow {
  key: string
  job: string
  name?: NameLabel[]
  family: string
  entity: string
  kind: string
  /** The series' labels from the metrics store: data from the stack, shown as text only. */
  labels: Record<string, string>
  shape: boolean
  level: boolean
  ratio: number
  since: string
  value: number
  lo: number
  hi: number
  values: number[] | null
  query: string
}

export interface HistoryPoint {
  at: string
  series: number
  anomalous: number
  lit: number
  /** Since the point before. */
  samples: number
  kmeans: number
  level: number
  trained: number
  /** Signals open: joining only, and promoted. */
  join: number
  open: number
  seconds: number
  heap_bytes: number
}

/** One modelled series in detail. */
export interface MetricMLSeries {
  key: string
  job: string
  name?: NameLabel[]
  family: string
  entity: string
  kind: string
  labels: Record<string, string>
  query: string
  step_seconds: number
  first: string
  retyped: boolean
  reverted: boolean
  constant: boolean
  /** Its values over its training window, oldest first. */
  values: { t: string; x: number }[] | null
  /** Its newest scored samples' bits, oldest first: c calm, k k-means, l level, b both. */
  tape: string
  band: [number, number]
  models: SeriesModel[] | null
  next_train?: string
  kept_old: number
  absorbed: number
  verdict: { kmeans: boolean; level: boolean; voters: number; agree: number; level_agree: number }
  ratio: number
  anomalous: boolean
  since?: string
  stats: { scored: number; kmeans: number; level: number; anomalous: number }
  /** The spans it was anomalous in over the last week, from the store. */
  intervals: { from: string; to: string }[]
}

export interface SeriesModel {
  from: string
  to: string
  lo: number
  hi: number
  flat: boolean
  integer: boolean
}

/**
 * The suppression rules with what each held back in the last `days` days, the rules people's noise feedback
 * suggests, and the problems one more noise label would suggest a rule for.
 */
export interface RulesReport {
  days: number
  rules: RuleState[]
  suggestions: RuleSuggestion[]
  almost: AlmostSuggestion[]
}

/** A rule from the configuration, whether it works, and what it held back. */
export interface RuleState {
  name: string
  action: Suppression['action']
  /** What it matches, in words, such as "every signal on host=dev1". */
  covers: string
  reason: string
  until: string
  end: string
  critical?: boolean
  /** working, ending (within a week) or ended. */
  state: 'working' | 'ending' | 'ended'
  /** Candidates it held back, findings it kept from notifying, and when it last held one back. */
  candidates: number
  quieted: number
  last?: string
}

/** A rule suggested for a problem at least two findings of which were marked noise, and none useful or wrong cause. */
export interface RuleSuggestion {
  problem: string
  /** Its findings' fingerprints, to find the problem elsewhere. */
  fingerprints: string[]
  /** The newest finding's title, from the LLM: text only. */
  title: string
  /**
   * The rules to add, the problem's own signal's first. A candidate is held back only when every signal of it matches
   * a rule, so a signal that joined its candidates needs one too: an alongside rule, which holds it back only next to
   * another rule's signal, never alone, and doesn't mark it as known noise.
   */
  rules: { name: string; covers: string; alongside?: boolean }[]
  /** The working rules that match some of its candidates' signals already. */
  existing?: string[]
  action: Suppression['action']
  /** How many of the candidates marked noise were critical, which a rule holds back only with `critical: true`. */
  critical?: number
  /** The rules as YAML, items for the configuration's suppress list. */
  yaml: string
  /** The problem's findings in the days, newest first, with their feedback. */
  findings: {
    short_id: string
    start: string
    verdict: string
    title: string
    feedback?: Feedback
    note?: string
  }[]
}

/** A problem with one finding marked noise: one more suggests a rule. */
export interface AlmostSuggestion {
  problem: string
  fingerprints: string[]
  title: string
  short_id: string
}
