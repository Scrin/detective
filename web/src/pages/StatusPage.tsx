import type { ReactNode } from 'react'
import { useStatus } from '../api/queries'
import type { Problem } from '../api/types'
import { LoggingPanel } from '../components/LoggingPanel'
import { ErrorBox, Loading, Panel } from '../components/ui'
import { formatAgo, formatCount, formatFull } from '../lib/format'
import { useNow, useTimezone } from '../lib/hooks'

function Stat({ label, children, sub }: { label: string; children: ReactNode; sub?: ReactNode }) {
  return (
    <div className="rounded-lg border border-zinc-800 bg-zinc-900/60 px-4 py-3">
      <p className="text-xs text-zinc-500">{label}</p>
      <p className="mt-1 text-lg font-semibold text-zinc-100">{children}</p>
      {sub && <p className="mt-0.5 truncate text-xs text-zinc-500">{sub}</p>}
    </div>
  )
}

/** What's wrong now, from the status; empty, it says so. Problem text can quote a backend's error: text only. */
function Problems({ problems, running, now, tz }: { problems: Problem[]; running: boolean; now: number; tz: string }) {
  if (problems.length === 0) {
    // Before the first evaluation, or in detective serve, nothing is known either way: the phase says why.
    if (!running) return null
    return (
      <section aria-label="Problems now" className="rounded-lg border border-zinc-800 bg-zinc-900/60 px-4 py-3">
        <p className="flex items-center gap-2 text-zinc-300">
          <span className="size-2 shrink-0 rounded-full bg-emerald-400" />
          Nothing is wrong now.
        </p>
      </section>
    )
  }
  return (
    <section aria-label="Problems now" className="rounded-lg border border-amber-500/30 bg-amber-500/10 px-4 py-3">
      <h2 className="text-xs font-semibold tracking-wide text-amber-300 uppercase">
        Problems now <span className="font-normal text-amber-300/70">· {problems.length}</span>
      </h2>
      <ul className="mt-2 space-y-2.5">
        {problems.map((p, i) => (
          <li key={`${p.kind}-${i}`} className="text-sm">
            <p className="break-words text-amber-50">{p.text}</p>
            {(p.since || p.metric) && (
              <p className="mt-0.5 text-xs text-amber-200/60">
                {p.since && <span title={formatFull(p.since, tz)}>since {formatAgo(p.since, now)}</span>}
                {p.since && p.metric && ' · '}
                {p.metric && (
                  <>
                    graph <span className="font-mono text-amber-200/80">{p.metric}</span>
                  </>
                )}
              </p>
            )}
          </li>
        ))}
      </ul>
    </section>
  )
}

export default function StatusPage() {
  const status = useStatus()
  const tz = useTimezone()
  const now = useNow(10_000)
  if (status.isPending) return <Loading what="the status" />
  if (status.isError) return <ErrorBox error={status.error} what="the status" />
  const s = status.data
  const running = s.phase === 'running'
  const errors = s.last_errors ?? []

  return (
    <div className="space-y-5">
      <div className="flex items-baseline gap-4">
        <h1 className="text-lg font-semibold text-zinc-50">Status</h1>
        <p className="text-zinc-400">
          Started {formatAgo(s.started, now)} · <span className="font-mono">{s.version}</span>
        </p>
      </div>

      <Problems problems={s.problems ?? []} running={running && !!s.last_evaluation} now={now} tz={tz} />

      <div className="grid grid-cols-2 gap-3 md:grid-cols-4">
        <Stat label="Phase" sub={s.interval && `evaluates every ${s.interval}`}>
          <span className={`inline-flex items-center gap-2 ${running ? '' : 'text-base'}`}>
            <span className={`size-2 shrink-0 rounded-full ${running ? 'bg-emerald-400' : 'bg-amber-400'}`} />
            {s.phase}
          </span>
        </Stat>
        <Stat label="Last evaluation" sub={s.last_evaluation && formatFull(s.last_evaluation, tz)}>
          {s.last_evaluation ? formatAgo(s.last_evaluation, now) : 'not yet'}
        </Stat>
        <Stat label="Evaluated up to" sub={s.evaluated_up_to && formatFull(s.evaluated_up_to, tz)}>
          {s.evaluated_up_to ? formatAgo(s.evaluated_up_to, now) : '—'}
        </Stat>
        <Stat label="Annotations">
          <span className={s.annotations === 'on' ? 'text-zinc-100' : 'text-base text-zinc-400'}>{s.annotations}</span>
        </Stat>
        <Stat label="Open candidates">{s.open_candidates}</Stat>
        <Stat label="Active signals">{s.active_signals}</Stat>
        <Stat label="Log templates" sub={`${formatCount(s.unclassified_templates)} waiting for a class`}>
          {formatCount(s.templates)}
        </Stat>
        <Stat label="Signals watched" sub={`${s.skipped?.length ?? 0} skipped`}>
          {s.signals?.length ?? 0}
        </Stat>
      </div>

      {errors.length > 0 && (
        <section className="rounded-lg border border-red-500/30 bg-red-500/10 px-4 py-3">
          <h2 className="text-xs font-semibold tracking-wide text-red-300 uppercase">Last evaluation’s errors</h2>
          <ul className="mt-1.5 space-y-1 font-mono text-xs break-all text-red-200/90">
            {errors.map((e) => (
              <li key={e}>{e}</li>
            ))}
          </ul>
        </section>
      )}

      <LoggingPanel />

      <div className="grid gap-5 lg:grid-cols-2">
        <Panel title="Skipped signals">
          {(s.skipped?.length ?? 0) === 0 ? (
            <p className="text-xs text-zinc-500">None: every signal has the series it needs.</p>
          ) : (
            <table className="w-full text-left text-xs">
              <tbody className="divide-y divide-zinc-800">
                {s.skipped!.map((k) => (
                  <tr key={k.name}>
                    <td className="py-1.5 pr-3 font-mono text-zinc-300">{k.name}</td>
                    <td className="py-1.5 text-zinc-500">{k.reason}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
        </Panel>
        <Panel title="Watching">
          {(s.scopes?.length ?? 0) > 0 && (
            <>
              <h3 className="text-xs text-zinc-500">Log scopes</h3>
              <div className="mt-1 mb-3 flex flex-wrap gap-1.5">
                {s.scopes!.map((x) => (
                  <span
                    key={x}
                    className="rounded bg-violet-500/10 px-1.5 py-px font-mono text-xs text-violet-200 ring-1 ring-violet-500/25 ring-inset"
                  >
                    {x}
                  </span>
                ))}
              </div>
            </>
          )}
          <h3 className="text-xs text-zinc-500">Signals</h3>
          <div className="mt-1 flex flex-wrap gap-1.5">
            {(s.signals ?? []).map((x) => (
              <span key={x} className="rounded bg-zinc-800 px-1.5 py-px font-mono text-xs text-zinc-300">
                {x}
              </span>
            ))}
            {(s.signals?.length ?? 0) === 0 && <span className="text-xs text-zinc-500">none</span>}
          </div>
        </Panel>
      </div>
    </div>
  )
}
