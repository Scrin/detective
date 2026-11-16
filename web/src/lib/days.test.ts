import { describe, expect, it } from 'vitest'
import { byDay, dayOf } from './days'

describe('byDay', () => {
  it('groups rows by their day in the time zone, calling today and yesterday by name', () => {
    const now = Date.parse('2026-11-16T10:00:00Z')
    const rows = ['2026-11-16T08:00:00Z', '2026-11-15T22:30:00Z', '2026-11-15T21:30:00Z', '2026-11-13T12:00:00Z']
    // In Helsinki 22:30 UTC on the 15th is already the 16th.
    const groups = byDay(rows, (r) => r, 'Europe/Helsinki', now)
    expect(groups.map((g) => [g.label, g.rows.length])).toEqual([
      ['Today', 2],
      ['Yesterday', 1],
      ['Fri 13 Nov', 1],
    ])
    expect(dayOf(rows[1]!, 'UTC')).toBe('2026-11-15')
  })
})
