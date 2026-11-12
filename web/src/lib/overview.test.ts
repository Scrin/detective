import { describe, expect, it } from 'vitest'
import type { Feedback, Finding, VerdictName } from '../api/types'
import { dayOf, daysBetween, overview, prompts, startOfDay } from './overview'

const tz = 'Europe/Helsinki'

function finding(
  start: string,
  verdict: VerdictName,
  opts: { notify?: boolean; feedback?: Feedback; prompt?: string } = {},
): Finding {
  return {
    id: start,
    short_id: start,
    fingerprint: 'fp',
    start,
    entity: {},
    verdict: {
      verdict,
      severity: opts.notify ? 'warning' : 'info',
      confidence: 'high',
      title: 't',
      summary: 's',
      causes: null,
      next_checks: null,
    },
    model: 'm',
    prompt: opts.prompt ?? 'triage/2',
    would_notify: !!opts.notify,
    feedback: opts.feedback,
  }
}

describe('days', () => {
  it('counts days in the configured timezone', () => {
    // 23:30 UTC is 01:30 the next day in Helsinki, in winter.
    expect(dayOf('2026-11-06T23:30:00Z', tz)).toBe('2026-11-07')
    expect(startOfDay('2026-11-07', tz).toISOString()).toBe('2026-11-06T22:00:00.000Z')
    // Summer time: UTC+3.
    expect(startOfDay('2026-07-01', tz).toISOString()).toBe('2026-06-30T21:00:00.000Z')
    expect(daysBetween('2026-10-30', '2026-11-02')).toEqual(['2026-10-30', '2026-10-31', '2026-11-01', '2026-11-02'])
  })
})

describe('overview', () => {
  const all = [
    finding('2026-11-05T19:00:00Z', 'anomaly', { notify: true, feedback: 'useful' }),
    finding('2026-11-06T10:00:00Z', 'anomaly', { notify: true, feedback: 'wrong-cause' }),
    finding('2026-11-06T11:00:00Z', 'anomaly', { notify: true }),
    finding('2026-11-06T12:00:00Z', 'expected', { feedback: 'noise' }),
    finding('2026-11-07T12:00:00Z', 'untriaged', { prompt: '' }),
    finding('2026-11-12T19:00:00Z', 'expected', { prompt: 'triage/3' }),
  ]
  const now = new Date('2026-11-12T22:00:00Z') // 13 Nov, 00:00 in Helsinki

  it("computes D5's numbers over the whole run", () => {
    const o = overview(all, {}, tz, now)
    expect(o.from.toISOString()).toBe('2026-11-04T22:00:00.000Z') // midnight of 5 Nov in Helsinki
    expect(o.days).toBe(8)
    expect(o.notify).toBe(3)
    expect(o.perDay).toBeCloseTo(3 / 8)
    expect(o.worstDay?.day).toBe('2026-11-06')
    expect(o.notifyReviewed).toBe(2)
    expect(o.usefulShare).toBe(0.5)
    expect(o.toReview).toBe(1)
    expect(o.labelled).toBe(3)
    expect(o.feedback.none).toEqual({ all: 3, notify: 1 })
    // Every day of the run has a row, and untriaged goes with inconclusive.
    expect(o.daily.map((d) => d.day)).toEqual(daysBetween('2026-11-05', '2026-11-13'))
    expect(o.daily.find((d) => d.day === '2026-11-07')?.findings).toEqual({ anomaly: 0, expected: 0, inconclusive: 1 })
  })

  it('narrows to a prompt version and a first day', () => {
    const o = overview(all, { prompt: 'triage/3' }, tz, now)
    expect(o.findings).toHaveLength(1)
    expect(o.notify).toBe(0)
    expect(o.usefulShare).toBeUndefined()
    const since = overview(all, { since: '2026-11-06' }, tz, now)
    expect(since.findings).toHaveLength(5)
    expect(since.days).toBe(7)
  })

  it('lists the prompt versions in order', () => {
    expect(prompts(all)).toEqual([
      { prompt: 'triage/2', count: 4 },
      { prompt: 'triage/3', count: 1 },
    ])
  })
})
