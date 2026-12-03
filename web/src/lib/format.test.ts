import { describe, expect, it } from 'vitest'
import { entityPairs, formatCost, formatDuration, formatRange, formatShort } from './format'

const tz = 'Europe/Helsinki'

describe('format', () => {
  it('shows times in the configured timezone', () => {
    expect(formatShort('2026-11-06T09:35:00Z', tz)).toBe('6 Nov, 11:35')
    expect(formatShort('2026-11-06T09:35:00Z', 'UTC')).toBe('6 Nov, 09:35')
  })

  it('shortens a range to what differs', () => {
    expect(formatRange('2026-11-06T09:35:00Z', '2026-11-06T10:10:00Z', tz)).toBe('6 Nov, 11:35–12:10')
    expect(formatRange('2026-11-06T21:30:00Z', '2026-11-06T22:30:00Z', tz)).toBe('6 Nov, 23:30 – 7 Nov, 00:30')
    expect(formatRange('2026-11-06T09:35:00Z', '2026-11-06T09:35:00Z', tz)).toBe('6 Nov, 11:35')
    expect(formatRange('2026-11-06T09:35:00Z', undefined, tz)).toBe('6 Nov, 11:35, ongoing')
  })

  it('rounds durations to what matters', () => {
    expect(formatDuration(20_000)).toBe('under a minute')
    expect(formatDuration(25 * 60_000)).toBe('25 min')
    expect(formatDuration(190 * 60_000)).toBe('3 h 10 min')
    expect(formatDuration(52 * 3_600_000)).toBe('2 d 4 h')
  })

  it('shows costs to the cent, and small ones to two digits', () => {
    expect(formatCost(1.254, 'EUR')).toBe('1.25 EUR')
    expect(formatCost(0.00312, 'EUR')).toBe('0.0031 EUR')
    expect(formatCost(0)).toBe('0.00')
  })
  it('keeps entity labels in order', () => {
    expect(entityPairs({ host: 'db1.example.com', container_name: 'postgres' })).toEqual([
      'host=db1.example.com',
      'container_name=postgres',
    ])
  })
})
