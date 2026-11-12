import type { Candidate, Link } from '../api/types'
import { formatNumber, formatRange, formatShort } from '../lib/format'
import { SeverityBadge } from './badges'
import { GrafanaLink, Panel } from './ui'

// A candidate's signals, with their links into Grafana, and the changes before it: in a finding's detail and a
// candidate's.

const linkLabels: Record<Link['name'], string> = { query: 'Query in Grafana', logs: 'Logs in Grafana' }

export function Signals({
  candidate: c,
  links,
  where,
  tz,
}: {
  candidate: Candidate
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
            {s.query && (
              <pre className="mt-1 overflow-x-auto rounded bg-zinc-950/70 px-2 py-1 font-mono text-[11px] text-zinc-400">
                {s.query}
              </pre>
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
