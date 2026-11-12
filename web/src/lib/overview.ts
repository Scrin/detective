import type { Feedback, Finding } from '../api/types'

// The evaluation overview's numbers, computed from the findings list. D5, the shadow run's success bar: at least 60%
// of the findings that would notify are useful, and at most 3 of them a day on average, counting those the daily
// cap would hold back as sent. M3 needs 50 findings with feedback.

export const usefulBar = 0.6
export const perDayBar = 3
export const labelledGoal = 50

/** Whether a finding went, or would go, to Alertmanager: what D5 counts as a notification. */
export const notifies = (f: Finding) => !!f.notified || f.would_notify

/** A calendar day in tz, as YYYY-MM-DD, which sorts and compares as text. */
export function dayOf(t: Date | string, tz: string): string {
  return new Intl.DateTimeFormat('en-CA', { timeZone: tz, year: 'numeric', month: '2-digit', day: '2-digit' }).format(
    new Date(t),
  )
}

/** Midnight in tz on the day YYYY-MM-DD, as a time. */
export function startOfDay(day: string, tz: string): Date {
  const [y, m, d] = day.split('-').map(Number) as [number, number, number]
  // Midnight UTC that day, moved by tz's offset at that moment; DST changes at night don't happen at midnight here.
  const utc = Date.UTC(y, m - 1, d)
  const parts = new Intl.DateTimeFormat('en-US', {
    timeZone: tz,
    hourCycle: 'h23',
    year: 'numeric',
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
  }).formatToParts(new Date(utc))
  const get = (t: string) => Number(parts.find((p) => p.type === t)?.value)
  const local = Date.UTC(get('year'), get('month') - 1, get('day'), get('hour') % 24, get('minute'))
  return new Date(utc - (local - utc))
}

/** The days from `from` to `to` inclusive, YYYY-MM-DD. */
export function daysBetween(from: string, to: string): string[] {
  const out: string[] = []
  for (let t = Date.parse(`${from}T12:00:00Z`); ; t += 86_400_000) {
    const day = new Date(t).toISOString().slice(0, 10)
    if (day > to) break
    out.push(day)
  }
  return out
}

export type VerdictGroup = 'anomaly' | 'expected' | 'inconclusive'

/** A finding's verdict for the charts: untriaged has no verdict, so it goes with inconclusive. */
export const verdictGroup = (f: Finding): VerdictGroup =>
  f.verdict.verdict === 'anomaly' || f.verdict.verdict === 'expected' ? f.verdict.verdict : 'inconclusive'

export interface Day {
  day: string
  findings: Record<VerdictGroup, number>
  notify: number
}

export interface Overview {
  /** The findings in the period, and when it starts: its first day's midnight. */
  findings: Finding[]
  from: Date
  /** How many days the period has run, for the average; at least one. */
  days: number
  notify: number
  perDay: number
  worstDay?: Day
  /** Findings that would notify: reviewed, useful among them, and still without feedback. */
  notifyReviewed: number
  notifyUseful: number
  toReview: number
  /** The useful share among reviewed findings that would notify, or undefined before any is reviewed. */
  usefulShare?: number
  labelled: number
  /** Feedback counts, overall and among findings that would notify; "none" counts those without. */
  feedback: Record<Feedback | 'none', { all: number; notify: number }>
  daily: Day[]
}

export interface Period {
  /** The first day counted, YYYY-MM-DD; undefined for the whole run, from the first finding. */
  since?: string
  /** A prompt version, such as triage/3, or undefined for all. */
  prompt?: string
}

/** The overview of findings over a period, in tz, at now. */
export function overview(all: Finding[], period: Period, tz: string, now: Date): Overview {
  let findings = all.filter((f) => !period.prompt || f.prompt === period.prompt)
  if (period.since) {
    const since = period.since
    findings = findings.filter((f) => dayOf(f.start, tz) >= since)
  }
  const first = period.since ?? (findings.length ? findings.map((f) => dayOf(f.start, tz)).sort()[0]! : dayOf(now, tz))
  const from = startOfDay(first, tz)
  const days = Math.max(1, (now.getTime() - from.getTime()) / 86_400_000)

  const byDay = new Map<string, Day>()
  for (const day of daysBetween(first, dayOf(now, tz))) {
    byDay.set(day, { day, findings: { anomaly: 0, expected: 0, inconclusive: 0 }, notify: 0 })
  }
  const feedback: Overview['feedback'] = {
    useful: { all: 0, notify: 0 },
    noise: { all: 0, notify: 0 },
    'wrong-cause': { all: 0, notify: 0 },
    none: { all: 0, notify: 0 },
  }
  for (const f of findings) {
    const d = byDay.get(dayOf(f.start, tz))
    if (d) {
      d.findings[verdictGroup(f)]++
      if (notifies(f)) d.notify++
    }
    const fb = f.feedback ?? 'none'
    feedback[fb].all++
    if (notifies(f)) feedback[fb].notify++
  }
  const daily = [...byDay.values()]
  const notify = findings.filter(notifies).length
  const notifyReviewed = notify - feedback.none.notify
  const worstDay = daily.reduce<Day | undefined>((w, d) => (d.notify > (w?.notify ?? 0) ? d : w), undefined)
  return {
    findings,
    from,
    days,
    notify,
    perDay: notify / days,
    worstDay,
    notifyReviewed,
    notifyUseful: feedback.useful.notify,
    toReview: feedback.none.notify,
    usefulShare: notifyReviewed ? feedback.useful.notify / notifyReviewed : undefined,
    labelled: findings.length - feedback.none.all,
    feedback,
    daily,
  }
}

/** The prompt versions among findings, oldest first, with how many findings each has. Untriaged findings have none. */
export function prompts(all: Finding[]): { prompt: string; count: number }[] {
  const counts = new Map<string, number>()
  for (const f of all) if (f.prompt) counts.set(f.prompt, (counts.get(f.prompt) ?? 0) + 1)
  return [...counts.entries()]
    .map(([prompt, count]) => ({ prompt, count }))
    .sort((a, b) => a.prompt.localeCompare(b.prompt, 'en', { numeric: true }))
}
