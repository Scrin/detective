import { useState } from 'react'
import type { Candidate } from '../api/types'
import { formatDuration, formatRange, formatShort } from '../lib/format'

/** How many signals the timeline shows before "Show all". */
const shownSignals = 12

/** A moment marked across the timeline, such as a verdict. */
export interface Mark {
  at: string
  label: string
}

/**
 * A candidate's signals on one time axis, each a bar from its start to its end, or to now while it's active, with
 * marks such as its verdicts across them: when each signal came, and which ones a judgement saw.
 */
export function Timeline({
  candidate: c,
  marks,
  now,
  tz,
}: {
  candidate: Candidate
  marks: Mark[]
  now: number
  tz: string
}) {
  const [all, setAll] = useState(false)
  const t = (iso: string) => new Date(iso).getTime()
  const ends = c.signals.map((s) => (s.end ? t(s.end) : c.end ? t(c.end) : now))
  const from = Math.min(t(c.start), ...c.signals.map((s) => t(s.start)), ...marks.map((m) => t(m.at)))
  const to = Math.max(c.end ? t(c.end) : now, ...ends, ...marks.map((m) => t(m.at)), from + 60_000)
  const x = (ms: number) => ((ms - from) / (to - from)) * 100
  const signals = all ? c.signals : c.signals.slice(0, shownSignals)

  return (
    <figure className="m-0">
      <figcaption className="sr-only">
        The candidate’s {c.signals.length} signals over time, from {formatShort(new Date(from).toISOString(), tz)}
      </figcaption>
      <div className="relative">
        <ul className="space-y-1">
          {signals.map((s, i) => {
            const start = t(s.start)
            const end = ends[i]!
            const range = formatRange(s.start, s.end ?? (c.end || undefined), tz)
            return (
              <li key={`${s.id}@${s.start}`} className="grid grid-cols-[minmax(0,11rem)_1fr] items-center gap-3">
                <span className="truncate font-mono text-xs text-zinc-400" title={`${s.detector} ${s.name}`}>
                  <span className="text-zinc-500">{s.detector}</span> {s.name}
                </span>
                <span className="relative h-4" title={`${s.detector} ${s.name}: ${range}`}>
                  <span
                    role="img"
                    aria-label={`${s.detector} ${s.name}, ${range}`}
                    className={`absolute inset-y-0.5 min-w-1 rounded-sm ${s.critical ? 'bg-red-400/80' : 'bg-indigo-400/70'}`}
                    style={{ left: `${x(start)}%`, width: `${Math.max(x(end) - x(start), 0.5)}%` }}
                  />
                </span>
              </li>
            )
          })}
        </ul>
        {/* The marks run down the bars' column, which starts after the labels' 11rem and the 0.75rem gap. */}
        <div className="pointer-events-none absolute inset-y-0 right-0 left-[11.75rem]">
          {marks.map((m) => (
            <span
              key={`${m.label}@${m.at}`}
              className="absolute inset-y-0 w-0.5 -translate-x-1/2 bg-amber-400/80"
              style={{ left: `${x(t(m.at))}%` }}
            />
          ))}
        </div>
      </div>
      <div className="mt-2 grid grid-cols-[minmax(0,11rem)_1fr] gap-3 text-[11px] text-zinc-500">
        <span />
        <span className="flex justify-between gap-2">
          <span>{formatShort(new Date(from).toISOString(), tz)}</span>
          <span>{formatDuration(to - from)}</span>
          <span>{c.end ? formatShort(new Date(to).toISOString(), tz) : 'now'}</span>
        </span>
      </div>
      <div className="mt-2 flex flex-wrap items-center gap-x-4 gap-y-1 text-xs text-zinc-500">
        {marks.length > 0 && (
          <span className="flex items-center gap-1.5">
            <span className="h-3 w-0.5 bg-amber-400/80" />
            {marks.map((m) => `${m.label} ${formatShort(m.at, tz)}`).join(', ')}
          </span>
        )}
        {c.signals.some((s) => s.critical) && (
          <span className="flex items-center gap-1.5">
            <span className="h-2 w-3 rounded-sm bg-red-400/80" />
            critical on its own evidence
          </span>
        )}
        {c.signals.length > shownSignals && (
          <button onClick={() => setAll(!all)} className="text-indigo-300 hover:text-indigo-200">
            {all ? 'Show the first 12' : `Show all ${c.signals.length} signals`}
          </button>
        )}
      </div>
    </figure>
  )
}
