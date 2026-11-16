// The API's responses, written by hand to match the Go types. The golden files in internal/webapi/testdata are real
// responses, and the tests load them, so a change on either side fails a test until the other side matches.

export type Severity = 'critical' | 'warning' | 'info'
export type VerdictName = 'anomaly' | 'expected' | 'inconclusive' | 'untriaged'
export type Confidence = 'high' | 'medium' | 'low'
export type Feedback = 'useful' | 'noise' | 'wrong-cause'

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
  /** Whether it qualifies for Alertmanager, shadow mode and the daily cap aside. */
  would_notify: boolean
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
  /** The verdict the finding's alert carries, when an earlier judgement notified and this one changed it. */
  alerted?: Verdict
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

export interface Usage {
  Requests: number
  Retries: number
  PromptTokens: number
  CompletionTokens: number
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
 * missed (older than triage is tried for, without a finding) or off (no LLM configured).
 */
export type TriageState = 'done' | 'waiting' | 'missed' | 'off'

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
  shadow: boolean
  min_severity: Severity
  max_per_day: number
  feedbacks: Feedback[]
  /** Where links into Grafana open; missing without Grafana. */
  grafana?: { url: string; org_id: number }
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
}

/** Something wrong with Detective now: what, with what to do, since when, and the metric to graph. */
export interface Problem {
  kind:
    | 'stalled'
    | 'store_failing'
    | 'reads_failing'
    | 'llm_failing'
    | 'triage_behind'
    | 'notifications_unsent'
    | 'annotations_off'
    | 'classification_behind'
    | 'signal_skipped'
    | 'plain_credential'
  text: string
  since?: string
  metric?: string
}
