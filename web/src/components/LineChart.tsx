import { useState } from 'react'
import { formatClock } from '../lib/format'

// One measure over time, small: a thin line over a faint area from zero, its newest value in the title, and the
// value at the pointer read out there instead while it hovers. For small multiples of a day's numbers.

export interface Point {
  /** Milliseconds since the epoch. */
  t: number
  v: number
}

const w = 300
const h = 72

export function LineChart({
  title,
  points,
  format,
  color = 'var(--chart-anomaly)',
  tz,
}: {
  title: string
  points: Point[]
  format: (v: number) => string
  /** A CSS colour, from the chart roles in index.css. */
  color?: string
  tz: string
}) {
  const [at, setAt] = useState<number>()
  if (points.length === 0) {
    return (
      <figure className="rounded-lg bg-zinc-900/60 p-3 ring-1 ring-zinc-800">
        <figcaption className="text-xs text-zinc-400">{title}</figcaption>
        <p className="mt-6 text-xs text-zinc-500">No points yet: the first evaluation adds one.</p>
      </figure>
    )
  }
  const t0 = points[0]!.t
  const t1 = points[points.length - 1]!.t
  const span = Math.max(t1 - t0, 1)
  const top = Math.max(...points.map((p) => p.v), 0) * 1.1 || 1
  const x = (t: number) => ((t - t0) / span) * w
  const y = (v: number) => h - 2 - (v / top) * (h - 6)
  const line = points.map((p, i) => `${i ? 'L' : 'M'} ${x(p.t).toFixed(1)} ${y(p.v).toFixed(1)}`).join(' ')
  const shown = at !== undefined ? points[at]! : points[points.length - 1]!
  return (
    <figure className="rounded-lg bg-zinc-900/60 p-3 ring-1 ring-zinc-800">
      <figcaption className="flex items-baseline justify-between gap-2 text-xs">
        <span className="text-zinc-400">{title}</span>
        <span className="font-mono text-zinc-200 tabular-nums">
          {format(shown.v)}
          <span className="ml-1.5 text-zinc-500">
            {at !== undefined ? formatClock(new Date(shown.t).toISOString(), tz) : 'now'}
          </span>
        </span>
      </figcaption>
      <svg
        viewBox={`0 0 ${w} ${h}`}
        preserveAspectRatio="none"
        className="mt-2 h-16 w-full"
        role="img"
        aria-label={`${title}: ${format(shown.v)} now`}
        onMouseMove={(e) => {
          const r = e.currentTarget.getBoundingClientRect()
          const t = t0 + ((e.clientX - r.left) / r.width) * span
          let best = 0
          for (let i = 1; i < points.length; i++)
            if (Math.abs(points[i]!.t - t) < Math.abs(points[best]!.t - t)) best = i
          setAt(best)
        }}
        onMouseLeave={() => setAt(undefined)}
      >
        <line x1={0} x2={w} y1={h - 2} y2={h - 2} stroke="var(--color-zinc-800)" vectorEffect="non-scaling-stroke" />
        <path d={`${line} L ${w} ${h - 2} L 0 ${h - 2} Z`} fill={color} opacity={0.12} />
        <path d={line} fill="none" stroke={color} strokeWidth={2} vectorEffect="non-scaling-stroke" />
        {at !== undefined && (
          <line
            x1={x(shown.t)}
            x2={x(shown.t)}
            y1={0}
            y2={h}
            stroke="var(--color-zinc-500)"
            strokeDasharray="2 3"
            vectorEffect="non-scaling-stroke"
          />
        )}
      </svg>
      <div className="mt-1 flex justify-between text-[10px] text-zinc-600">
        <span>{formatClock(new Date(t0).toISOString(), tz)}</span>
        <span>{formatClock(new Date(t1).toISOString(), tz)}</span>
      </div>
    </figure>
  )
}
