// Times show in the configured timezone, as in the CLI and Grafana annotations, so the same finding reads the same
// everywhere.

const formatters = new Map<string, Intl.DateTimeFormat>()

function formatter(tz: string, kind: 'short' | 'full' | 'clock' | 'day'): Intl.DateTimeFormat {
  const key = `${tz}/${kind}`
  let f = formatters.get(key)
  if (!f) {
    const options: Record<typeof kind, Intl.DateTimeFormatOptions> = {
      short: { day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit' },
      full: {
        weekday: 'short',
        day: 'numeric',
        month: 'short',
        year: 'numeric',
        hour: '2-digit',
        minute: '2-digit',
        second: '2-digit',
        timeZoneName: 'short',
      },
      clock: { hour: '2-digit', minute: '2-digit' },
      day: { weekday: 'short', day: 'numeric', month: 'short' },
    }
    f = new Intl.DateTimeFormat('en-GB', { timeZone: tz, hourCycle: 'h23', ...options[kind] })
    formatters.set(key, f)
  }
  return f
}

/** "6 Nov, 11:35" */
export const formatShort = (iso: string, tz: string) => formatter(tz, 'short').format(new Date(iso))

/** "Fri 6 Nov 2026, 11:35:12 EET" */
export const formatFull = (iso: string, tz: string) => formatter(tz, 'full').format(new Date(iso))

/** "11:35" */
export const formatClock = (iso: string, tz: string) => formatter(tz, 'clock').format(new Date(iso))

/** "Fri 6 Nov" */
export const formatDay = (iso: string, tz: string) => formatter(tz, 'day').format(new Date(iso))

/** "6 Nov, 11:35–12:10"; with both dates when it spans midnight, and one time when it's a moment. */
export function formatRange(start: string, end: string | undefined, tz: string): string {
  if (!end) return `${formatShort(start, tz)}, ongoing`
  if (formatShort(start, tz) === formatShort(end, tz)) return formatShort(start, tz)
  if (formatDay(start, tz) === formatDay(end, tz)) return `${formatShort(start, tz)}–${formatClock(end, tz)}`
  return `${formatShort(start, tz)} – ${formatShort(end, tz)}`
}

/** "under a minute", "25 min", "3 h 10 min", "2 d 4 h" */
export function formatDuration(ms: number): string {
  const min = Math.round(ms / 60_000)
  if (min < 1) return 'under a minute'
  if (min < 60) return `${min} min`
  const h = Math.floor(min / 60)
  if (h < 24) return min % 60 ? `${h} h ${min % 60} min` : `${h} h`
  const d = Math.floor(h / 24)
  return h % 24 ? `${d} d ${h % 24} h` : `${d} d`
}

/** "just now", "4 min ago", "3 h ago", "2 d ago" */
export function formatAgo(iso: string, now: number = Date.now()): string {
  const ms = now - new Date(iso).getTime()
  if (ms < 60_000) return 'just now'
  return `${formatDuration(ms)} ago`
}

const numbers = new Intl.NumberFormat('en-GB', { maximumSignificantDigits: 3 })

/** A signal's value, to three significant digits: "0.972", "120", "17,700". */
export const formatNumber = (v: number) => numbers.format(v)

// en-US's abbreviations, as en-GB's lower-case m reads as metres.
const compact = new Intl.NumberFormat('en-US', { notation: 'compact', maximumSignificantDigits: 3 })

/** A number in a few characters, for a chart's labels: "638M", "1.23B", "0.0412". */
export const formatCompact = (v: number) => compact.format(v)

const counts = new Intl.NumberFormat('en-GB')

/** "17,676" */
export const formatCount = (v: number) => counts.format(v)

const costs = new Intl.NumberFormat('en-GB', { minimumFractionDigits: 2, maximumFractionDigits: 2 })
const smallCosts = new Intl.NumberFormat('en-GB', { maximumSignificantDigits: 2 })

/** An LLM cost in its configured currency, such as "1.25 EUR", or "0.0031 EUR" for under a cent; plain without one. */
export function formatCost(v: number, currency?: string): string {
  const n = v !== 0 && Math.abs(v) < 0.01 ? smallCosts.format(v) : costs.format(v)
  return currency ? `${n} ${currency}` : n
}

/** A finding's entity, as "label=value" pairs in the API's order. */
export const entityPairs = (entity: Record<string, string>) => Object.entries(entity).map(([k, v]) => `${k}=${v}`)

const sizes = new Intl.NumberFormat('en-GB', { maximumFractionDigits: 1 })

/** A size in bytes: "512 B", "46.2 kB", "16.9 MB". */
export function formatBytes(v: number): string {
  const units = ['B', 'kB', 'MB', 'GB', 'TB']
  let i = 0
  while (v >= 1000 && i < units.length - 1) {
    v /= 1000
    i++
  }
  return `${sizes.format(v)} ${units[i]}`
}
