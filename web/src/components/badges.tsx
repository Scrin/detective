import type { Confidence, Feedback, Finding, Severity, Suppression, TriageState, VerdictName } from '../api/types'

const base =
  'inline-flex items-center gap-1 rounded px-1.5 py-px text-xs font-medium whitespace-nowrap ring-1 ring-inset'

const severityStyles: Record<Severity, string> = {
  critical: 'bg-red-500/15 text-red-300 ring-red-500/30',
  warning: 'bg-amber-500/15 text-amber-300 ring-amber-500/30',
  info: 'bg-sky-500/10 text-sky-300 ring-sky-500/25',
}

export function SeverityBadge({ severity }: { severity: Severity }) {
  return <span className={`${base} ${severityStyles[severity] ?? severityStyles.info}`}>{severity}</span>
}

const verdictStyles: Record<VerdictName, string> = {
  anomaly: 'bg-violet-500/15 text-violet-300 ring-violet-500/30',
  expected: 'bg-zinc-500/10 text-zinc-400 ring-zinc-500/20',
  inconclusive: 'bg-transparent text-zinc-400 ring-zinc-600',
  untriaged: 'bg-transparent text-zinc-500 italic ring-zinc-700',
}

export function VerdictBadge({ verdict }: { verdict: VerdictName }) {
  return <span className={`${base} ${verdictStyles[verdict] ?? verdictStyles.inconclusive}`}>{verdict}</span>
}

export const feedbackLabels: Record<Feedback, string> = {
  useful: 'Useful',
  noise: 'Noise',
  'wrong-cause': 'Wrong cause',
}

const feedbackStyles: Record<Feedback, string> = {
  useful: 'bg-emerald-500/15 text-emerald-300 ring-emerald-500/30',
  noise: 'bg-zinc-500/15 text-zinc-300 ring-zinc-500/30',
  'wrong-cause': 'bg-orange-500/15 text-orange-300 ring-orange-500/30',
}

export function FeedbackBadge({ feedback }: { feedback: Feedback }) {
  return <span className={`${base} ${feedbackStyles[feedback]}`}>{feedbackLabels[feedback]}</span>
}

const confidenceBars: Record<Confidence, number> = { low: 1, medium: 2, high: 3 }

/** Three bars, filled as far as the model's confidence goes, with the word for screen readers and tooltips. */
export function ConfidenceMeter({ confidence }: { confidence: Confidence }) {
  const filled = confidenceBars[confidence] ?? 0
  return (
    <span className="inline-flex items-center gap-1.5 text-xs text-zinc-400" title={`${confidence} confidence`}>
      <span className="inline-flex items-end gap-px" aria-hidden>
        {['h-[7px]', 'h-[10px]', 'h-[13px]'].map((height, i) => (
          <span key={height} className={`w-1 rounded-sm ${height} ${i < filled ? 'bg-indigo-400' : 'bg-zinc-700'}`} />
        ))}
      </span>
      {confidence}
    </span>
  )
}

/** Whether a finding went, or would go, to Alertmanager. */
export function NotifyMark({
  notified,
  wouldNotify,
  shadow,
  suppressed,
}: {
  notified?: boolean
  wouldNotify: boolean
  shadow: boolean
  /** The quiet suppression rule that kept the finding from notifying, if any. */
  suppressed?: Suppression
}) {
  if (notified) return <span className={`${base} bg-violet-500/20 text-violet-200 ring-violet-400/40`}>notified</span>
  if (suppressed) {
    return (
      <span
        className={`${base} bg-transparent text-zinc-400 ring-zinc-600`}
        title={`Quieted by the suppression rule ${suppressed.rule}: ${suppressed.reason}`}
      >
        quieted
      </span>
    )
  }
  if (!wouldNotify) return null
  return (
    <span
      className={`${base} bg-transparent text-violet-300 ring-violet-500/40`}
      title={shadow ? 'Shadow mode: this would have gone to Alertmanager' : 'Qualified, but held back by the daily cap'}
    >
      would notify
    </span>
  )
}

const triageTitles: Record<Exclude<TriageState, 'done'>, [string, string]> = {
  waiting: ['waiting for triage', 'Triage comes a few minutes after a candidate starts, and is retried for 6 hours.'],
  missed: ['never triaged', 'Older than 6 hours without a finding: Detective wasn’t running to triage it.'],
  off: ['not triaged', 'Detective has no LLM configured, so candidates aren’t triaged.'],
  suppressed: ['suppressed', 'A suppression rule holds it back, so it isn’t triaged.'],
}

/** A candidate's triage: its finding's verdict and severity once it's done, otherwise why there's no finding. */
export function TriageMark({
  triage,
  finding,
  suppressed,
}: {
  triage: TriageState
  finding?: Finding
  /** The suppression rule holding the candidate back, if any, named on a suppressed one. */
  suppressed?: Suppression
}) {
  if (triage === 'suppressed' && suppressed) {
    return (
      <span
        className="inline-flex items-center gap-1.5 text-xs text-zinc-400"
        title={`The suppression rule ${suppressed.rule} holds it back, so it isn’t triaged: ${suppressed.reason}`}
      >
        suppressed · <span className="font-mono">{suppressed.rule}</span>
      </span>
    )
  }
  if (triage === 'done' && finding) {
    return (
      <span className="inline-flex flex-wrap items-center gap-1.5">
        <VerdictBadge verdict={finding.verdict.verdict} />
        <SeverityBadge severity={finding.verdict.severity} />
      </span>
    )
  }
  const [label, title] = triageTitles[triage as Exclude<TriageState, 'done'>] ?? triageTitles.missed
  return (
    <span className="inline-flex items-center gap-1.5 text-xs text-zinc-400" title={title}>
      {triage === 'waiting' && <span className="size-1.5 animate-pulse rounded-full bg-violet-400" />}
      {label}
    </span>
  )
}
