import { formatDay } from './format'

/** A list's rows grouped by the calendar day they started on, in tz, newest day first as the rows come. */
export interface DayGroup<T> {
  /** YYYY-MM-DD. */
  day: string
  /** "Fri 13 Nov", or "Today" and "Yesterday". */
  label: string
  rows: T[]
}

/** A day in tz as YYYY-MM-DD, which sorts and compares as text. */
export function dayOf(t: string | number | Date, tz: string): string {
  return new Intl.DateTimeFormat('en-CA', { timeZone: tz, year: 'numeric', month: '2-digit', day: '2-digit' }).format(
    new Date(t),
  )
}

/** Groups rows, already in order, by the day start(row) falls on in tz; days keep the rows' order. */
export function byDay<T>(rows: T[], start: (row: T) => string, tz: string, now: number): DayGroup<T>[] {
  const today = dayOf(now, tz)
  const yesterday = dayOf(now - 86_400_000, tz)
  const groups: DayGroup<T>[] = []
  for (const row of rows) {
    const day = dayOf(start(row), tz)
    let g = groups[groups.length - 1]
    if (!g || g.day !== day) {
      const label = day === today ? 'Today' : day === yesterday ? 'Yesterday' : formatDay(start(row), tz)
      g = { day, label, rows: [] }
      groups.push(g)
    }
    g.rows.push(row)
  }
  return groups
}
