import { useState } from 'react'
import { formatCount, formatDay } from '../lib/format'

// Columns by day, stacked when there's more than one series, in plain HTML: thin columns with a 2px surface gap
// between stacked parts and rounded tops, a tooltip on hover and keyboard focus, a legend for two or more series, an
// optional limit drawn across, and the same numbers as a table.

export interface Series {
  key: string
  label: string
  /** A CSS colour, from the chart roles in index.css. */
  color: string
}

export interface Column {
  /** YYYY-MM-DD. */
  day: string
  values: Record<string, number>
}

/** A round top for a count axis, at or above max: 1, 2, 4, 5 or 10 times a power of ten. */
function niceMax(max: number): number {
  if (max <= 0) return 1
  const p = 10 ** Math.floor(Math.log10(max))
  return ([1, 2, 4, 5, 10].map((m) => m * p).find((v) => v >= max) ?? 10 * p) as number
}

const height = 140

// en-US for the capital K and M: in British English's compact form, "2m" reads as two minutes.
const compact = new Intl.NumberFormat('en-US', { notation: 'compact', maximumFractionDigits: 1 })

/** An axis tick: whole numbers as they are, from ten thousand on shortened, such as 20K or 1.5M. */
const tickText = (v: number) => (v >= 10_000 ? compact.format(v) : String(v))

export function ColumnChart({
  title,
  columns,
  series,
  limit,
  maxLabels = 8,
}: {
  title: string
  columns: Column[]
  series: Series[]
  limit?: { value: number; label: string }
  /** How many day labels fit under the columns: fewer in a narrow panel. */
  maxLabels?: number
}) {
  const [active, setActive] = useState<number | null>(null)
  const totals = columns.map((c) => series.reduce((sum, s) => sum + (c.values[s.key] ?? 0), 0))
  const top = niceMax(Math.max(...totals, limit?.value ?? 0))
  // Whole numbers only: these are counts.
  const ticks = Number.isInteger(top / 2) ? [0, top / 2, top] : [0, top]
  const y = (v: number) => (v / top) * height
  // Day labels that fit: the first, the last, and evenly between.
  const every = Math.max(1, Math.ceil(columns.length / maxLabels))
  const labelled = (i: number) => i === columns.length - 1 || (i % every === 0 && columns.length - 1 - i >= every / 2)
  const day = (d: string) => formatDay(`${d}T12:00:00Z`, 'UTC')
  const current = active === null ? undefined : columns[active]

  return (
    <figure className="m-0">
      <figcaption className="sr-only">{title}</figcaption>
      {series.length > 1 && (
        <ul className="mb-3 flex flex-wrap gap-x-4 gap-y-1 text-xs text-zinc-400" aria-label="Legend">
          {series.map((s) => (
            <li key={s.key} className="flex items-center gap-1.5">
              <span className="size-2.5 rounded-sm" style={{ background: s.color }} />
              {s.label}
            </li>
          ))}
        </ul>
      )}
      <div className="flex gap-2 pt-2">
        <div
          className="relative shrink-0 text-right text-[11px] text-zinc-500 tabular-nums"
          style={{ height, width: Math.max(...ticks.map((t) => tickText(t).length)) * 7 + 4 }}
        >
          {ticks.map((t) => (
            <span key={t} className="absolute right-0 -translate-y-1/2 whitespace-nowrap" style={{ bottom: y(t) }}>
              {tickText(t)}
            </span>
          ))}
        </div>
        <div className="relative min-w-0 flex-1">
          <div className="relative" style={{ height }}>
            {ticks.map((t) => (
              <div
                key={t}
                className={`absolute inset-x-0 h-px ${t === 0 ? 'bg-zinc-700' : 'bg-zinc-800/80'}`}
                style={{ bottom: y(t) }}
              />
            ))}
            {limit && (
              <div className="absolute inset-x-0 z-10 h-px bg-zinc-400/70" style={{ bottom: y(limit.value) }}>
                <span className="absolute right-0 bottom-1 bg-zinc-900/90 px-1 text-[11px] text-zinc-300">
                  {limit.label}
                </span>
              </div>
            )}
            <div className="absolute inset-0 flex">
              {columns.map((c, i) => (
                <div
                  key={c.day}
                  tabIndex={0}
                  role="img"
                  aria-label={`${day(c.day)}: ${series.map((s) => `${formatCount(c.values[s.key] ?? 0)} ${s.label}`).join(', ')}`}
                  onMouseEnter={() => setActive(i)}
                  onMouseLeave={() => setActive(null)}
                  onFocus={() => setActive(i)}
                  onBlur={() => setActive(null)}
                  className={`flex h-full min-w-0 flex-1 cursor-default flex-col-reverse items-center gap-[2px] rounded-sm focus-visible:outline-1 ${
                    active === i ? 'bg-zinc-800/40' : ''
                  }`}
                >
                  {series.map((s, j) => {
                    const v = c.values[s.key] ?? 0
                    if (!v) return null
                    const topmost = series.slice(j + 1).every((n) => !c.values[n.key])
                    return (
                      <div
                        key={s.key}
                        className={`w-3/5 max-w-6 ${topmost ? 'rounded-t' : ''}`}
                        style={{ height: Math.max(y(v) - 2, 1), background: s.color, opacity: active === i ? 1 : 0.9 }}
                      />
                    )
                  })}
                </div>
              ))}
            </div>
            {current && active !== null && (
              <div
                className="pointer-events-none absolute z-20 -translate-x-1/2 rounded-md border border-zinc-700 bg-zinc-900 px-2.5 py-1.5 text-xs shadow-lg"
                style={{
                  left: `${((active + 0.5) / columns.length) * 100}%`,
                  bottom: Math.min(y(totals[active] ?? 0) + 8, height - 20),
                }}
              >
                <p className="mb-1 whitespace-nowrap text-zinc-400">{day(current.day)}</p>
                {series.map((s) => (
                  <p key={s.key} className="flex items-center gap-2 whitespace-nowrap">
                    <span className="h-0.5 w-3 rounded-full" style={{ background: s.color }} />
                    <span className="font-semibold text-zinc-50 tabular-nums">
                      {formatCount(current.values[s.key] ?? 0)}
                    </span>
                    <span className="text-zinc-400">{s.label}</span>
                  </p>
                ))}
              </div>
            )}
          </div>
          <div className="mt-1 flex text-[11px] text-zinc-500">
            {columns.map((c, i) => (
              <span key={c.day} className="min-w-0 flex-1 text-center whitespace-nowrap">
                {labelled(i) ? day(c.day) : ''}
              </span>
            ))}
          </div>
        </div>
      </div>
      <details className="mt-2 text-xs text-zinc-500">
        <summary className="w-fit hover:text-zinc-300">As a table</summary>
        <table className="mt-2 w-full text-left tabular-nums">
          <thead className="text-zinc-500">
            <tr>
              <th className="py-1 pr-3 font-medium">Day</th>
              {series.map((s) => (
                <th key={s.key} className="py-1 pr-3 font-medium">
                  {s.label}
                </th>
              ))}
            </tr>
          </thead>
          <tbody className="text-zinc-300">
            {columns.map((c) => (
              <tr key={c.day} className="border-t border-zinc-800/70">
                <td className="py-1 pr-3">{day(c.day)}</td>
                {series.map((s) => (
                  <td key={s.key} className="py-1 pr-3">
                    {formatCount(c.values[s.key] ?? 0)}
                  </td>
                ))}
              </tr>
            ))}
          </tbody>
        </table>
      </details>
    </figure>
  )
}
