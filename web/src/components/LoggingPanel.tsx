import { useState } from 'react'
import { useChangeLogLevels, useLogLevels } from '../api/queries'
import type { LogState } from '../api/types'
import { formatClock, formatDuration } from '../lib/format'
import { useNow, useTimezone } from '../lib/hooks'
import { ErrorBox, Loading, Panel } from './ui'

const durations = [
  { value: '15m', label: '15 min' },
  { value: '1h', label: '1 hour' },
  { value: '4h', label: '4 hours' },
  { value: '24h', label: '24 hours' },
]

/** The logging levels now, and a form to change them for a while; they revert by themselves. */
export function LoggingPanel() {
  const log = useLogLevels()
  if (log.isPending) return <Loading what="the log levels" />
  if (log.isError) return <ErrorBox error={log.error} what="the log levels" />
  // A fresh form for each state the server reports, so a change or a revert shows in it.
  return <LoggingForm key={JSON.stringify([log.data.effective, log.data.until])} state={log.data} />
}

function LoggingForm({ state }: { state: LogState }) {
  const tz = useTimezone()
  const now = useNow(10_000)
  const change = useChangeLogLevels()
  const [level, setLevel] = useState(state.effective.level)
  const [components, setComponents] = useState<Record<string, string>>(state.effective.components)
  const [duration, setDuration] = useState('1h')
  const [perComponent, setPerComponent] = useState(Object.keys(state.effective.components).length > 0)
  const overrides = (l: Record<string, string>) =>
    Object.entries(l)
      .map(([c, v]) => `${c}: ${v}`)
      .join(', ')
  const pending = change.set.isPending || change.reset.isPending
  const error = change.set.error ?? change.reset.error

  return (
    <Panel
      title="Logging"
      aside={
        <span className="text-xs text-zinc-500">
          configured: {state.configured.level}
          {Object.keys(state.configured.components).length > 0 && ` (${overrides(state.configured.components)})`}
        </span>
      }
    >
      <p className="text-zinc-300">
        Now <span className="font-mono text-zinc-100 uppercase">{state.effective.level}</span>
        {Object.keys(state.effective.components).length > 0 && (
          <span className="font-mono text-zinc-400"> ({overrides(state.effective.components)})</span>
        )}
        {state.until ? (
          <span className="text-violet-300">
            {' '}
            until {formatClock(state.until, tz)}, back to the configured levels in{' '}
            {formatDuration(new Date(state.until).getTime() - now)}
          </span>
        ) : (
          <span className="text-zinc-500">, as configured</span>
        )}
      </p>

      <div className="mt-3 flex flex-wrap items-center gap-2 text-xs">
        <label className="flex items-center gap-1.5 text-zinc-400">
          Level
          <LevelSelect value={level} onChange={setLevel} levels={state.levels} />
        </label>
        <label className="flex items-center gap-1.5 text-zinc-400">
          for
          <select
            value={duration}
            onChange={(e) => setDuration(e.target.value)}
            className="rounded-md bg-zinc-900 px-2 py-1 text-zinc-100 ring-1 ring-zinc-800 focus:outline-none"
          >
            {durations.map((d) => (
              <option key={d.value} value={d.value}>
                {d.label}
              </option>
            ))}
          </select>
        </label>
        <button
          onClick={() => change.set.mutate({ level, components: perComponent ? components : {}, for: duration })}
          disabled={pending}
          className="rounded-md bg-violet-500/20 px-3 py-1 font-medium text-violet-100 ring-1 ring-violet-400/50 hover:bg-violet-500/30 disabled:opacity-60"
        >
          Apply
        </button>
        {state.until && (
          <button
            onClick={() => change.reset.mutate()}
            disabled={pending}
            className="rounded-md px-3 py-1 text-zinc-300 ring-1 ring-zinc-700 hover:bg-zinc-800 disabled:opacity-60"
          >
            Back to configured
          </button>
        )}
        <button
          onClick={() => setPerComponent(!perComponent)}
          className="ml-auto text-indigo-300 hover:text-indigo-200"
        >
          {perComponent ? 'Same level for every component' : 'Per component…'}
        </button>
      </div>

      {perComponent && (
        <div className="mt-3 grid grid-cols-2 gap-x-4 gap-y-1.5 sm:grid-cols-3 lg:grid-cols-4">
          {state.components.map((c) => (
            <label key={c} className="flex items-center gap-2 text-xs text-zinc-400">
              <span className="w-20 font-mono">{c}</span>
              <LevelSelect
                value={components[c] ?? ''}
                onChange={(v) =>
                  setComponents((prev) => {
                    const next = { ...prev }
                    if (v) next[c] = v
                    else delete next[c]
                    return next
                  })
                }
                levels={state.levels}
                inherit
              />
            </label>
          ))}
        </div>
      )}

      {error && <p className="mt-2 text-xs text-red-300">Not changed: {error.message}</p>}
      <p className="mt-3 text-xs text-zinc-500">
        Changes revert by themselves, after {hours(state.max_for)} at most. TRACE writes a great deal: use it for one
        component, for minutes.
      </p>
    </Panel>
  )
}

function LevelSelect({
  value,
  onChange,
  levels,
  inherit = false,
}: {
  value: string
  onChange: (v: string) => void
  levels: string[]
  inherit?: boolean
}) {
  return (
    <select
      value={value}
      onChange={(e) => onChange(e.target.value)}
      className="rounded-md bg-zinc-900 px-2 py-1 text-zinc-100 ring-1 ring-zinc-800 focus:outline-none"
    >
      {inherit && <option value="">as above</option>}
      {levels.map((l) => (
        <option key={l} value={l}>
          {l}
        </option>
      ))}
    </select>
  )
}

/** "24 hours" for a Go duration of whole hours such as "24h0m0s"; other durations as they are. */
function hours(d: string): string {
  const m = /^(\d+)h0m0s$/.exec(d)
  return m ? `${m[1]} hours` : d
}
