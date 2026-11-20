import { Link as RouterLink } from 'react-router'
import type { Candidate, Finding, Link } from '../api/types'
import { formatNumber, formatRange, formatShort } from '../lib/format'
import { seriesLink } from '../lib/series'
import { SeverityBadge } from './badges'
import Spark from './Spark'
import { GrafanaLink, Panel } from './ui'

// A candidate's signals, with their links into Grafana, and the changes before it: in a finding's detail and a
// candidate's.

const linkLabels: Record<Link['name'], string> = { query: 'Query in Grafana', logs: 'Logs in Grafana' }

/** Whether the finding's latest judgement saw a signal: one that joined after it is waiting to be judged again. */
function judgedNote(f: Finding | undefined, id: string): string | undefined {
  if (!f?.signals?.length) return undefined
  if (!f.signals.includes(id)) return 'joined after the verdict'
  if (f.added?.includes(id)) return 'joined, judged again'
  return undefined
}

export function Signals({
  candidate: c,
  finding,
  links,
  where,
  tz,
}: {
  candidate: Candidate
  /** The candidate's finding, to mark the signals that joined after a judgement. */
  finding?: Finding
  /** Each signal's links into Grafana, in order. */
  links?: Link[][]
  where?: string
  tz: string
}) {
  return (
    <Panel title={`Signals (${c.signals.length})`}>
      <ul className="divide-y divide-zinc-800">
        {c.signals.map((s, i) => (
          <li key={`${s.id}@${s.start}`} className="py-2 first:pt-0 last:pb-0">
            <div className="flex flex-wrap items-center gap-2 text-xs">
              <span className="rounded bg-indigo-500/10 px-1.5 py-px font-medium text-indigo-300 ring-1 ring-indigo-500/25 ring-inset">
                {s.detector}
              </span>
              <span className="font-mono text-zinc-400">{s.name}</span>
              {s.critical && <SeverityBadge severity="critical" />}
              {s.join_only && (
                <span
                  className="text-zinc-500"
                  title="It joins other signals' candidates and never opens one of its own"
                >
                  evidence only
                </span>
              )}
              {judgedNote(finding, s.id) && <span className="text-amber-300/90">{judgedNote(finding, s.id)}</span>}
              <span className="ml-auto text-zinc-500">{formatRange(s.start, s.end, tz)}</span>
            </div>
            <p className="mt-1 text-zinc-200">{s.summary}</p>
            <p className="mt-0.5 text-xs text-zinc-500">
              value <span className="font-mono text-zinc-300">{formatNumber(s.value)}</span>, usually{' '}
              <span className="font-mono text-zinc-300">{formatNumber(s.baseline)}</span>
              {s.source && <> · from {s.source}</>}
              {links?.[i]?.map((l) => (
                <span key={l.name}>
                  {' · '}
                  <GrafanaLink href={l.url} title={where}>
                    {linkLabels[l.name] ?? l.name}
                  </GrafanaLink>
                </span>
              ))}
            </p>
            {s.series && s.series.length > 0 ? (
              <ul className="mt-1 space-y-1">
                {s.series.map((n) => (
                  <li key={n.query} className="flex items-center gap-3 rounded bg-zinc-950/70 px-2 py-1 text-xs">
                    <div className="min-w-0 flex-1">
                      <div className="overflow-x-auto font-mono text-[11px] whitespace-nowrap text-zinc-400">
                        {n.key ? (
                          <RouterLink
                            to={seriesLink(n.key)}
                            className="hover:text-violet-200"
                            title="Its page: its values, its models and when it was anomalous"
                          >
                            {n.query}
                          </RouterLink>
                        ) : (
                          n.query
                        )}
                      </div>
                      <div className="text-zinc-500">
                        {n.kind} · {n.shape && n.level ? 'shape and level' : n.shape ? 'shape' : 'level'} · now{' '}
                        <span className="font-mono text-zinc-300">{formatNumber(n.value)}</span>, usually{' '}
                        <span className="font-mono text-zinc-300">
                          {formatNumber(n.lo)}–{formatNumber(n.hi)}
                        </span>{' '}
                        · since {formatShort(n.since, tz)}
                      </div>
                    </div>
                    {n.values && <Spark values={n.values} lo={n.lo} hi={n.hi} hot />}
                  </li>
                ))}
              </ul>
            ) : (
              s.query && (
                <pre className="mt-1 overflow-x-auto rounded bg-zinc-950/70 px-2 py-1 font-mono text-[11px] text-zinc-400">
                  {s.query}
                </pre>
              )
            )}
            {s.examples?.map((ex) => (
              <pre
                key={ex}
                className="mt-1 overflow-x-auto rounded bg-zinc-950/70 px-2 py-1 font-mono text-[11px] text-zinc-400"
              >
                {ex}
              </pre>
            ))}
          </li>
        ))}
      </ul>
      {c.changes && c.changes.length > 0 && (
        <div className="mt-3 border-t border-zinc-800 pt-3">
          <h3 className="text-xs font-medium text-zinc-500">Changes before it</h3>
          <ul className="mt-1 space-y-0.5 text-zinc-300">
            {c.changes.map((ch) => (
              <li key={`${ch.at}${ch.detail}`}>
                <span className="mr-2 font-mono text-xs text-zinc-500">{formatShort(ch.at, tz)}</span>
                {ch.detail}
              </li>
            ))}
          </ul>
        </div>
      )}
    </Panel>
  )
}
