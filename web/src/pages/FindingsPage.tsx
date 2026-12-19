import { useMemo, useRef, useState } from 'react'
import { Link, useNavigate, useSearchParams } from 'react-router'
import { pageRows, ranges, useFindings, useSettings, type Range } from '../api/queries'
import type { Finding, Severity, VerdictName } from '../api/types'
import { ConfidenceMeter, FeedbackBadge, NotifyMark, SeverityBadge, VerdictBadge } from '../components/badges'
import { ErrorBox, Kbd, Loading } from '../components/ui'
import { byDay } from '../lib/days'
import { entityPairs, formatDuration, formatFull, formatShort } from '../lib/format'
import { useHotkeys, useNow, useTimezone, useTitle, useWide } from '../lib/hooks'

const verdicts: VerdictName[] = ['anomaly', 'expected', 'inconclusive', 'untriaged']
const severities: Severity[] = ['critical', 'warning', 'info']

/** The list's filters, kept in the URL so a view can be bookmarked and survives going back. */
function useFilters() {
  const [params, setParams] = useSearchParams()
  const range = ranges.some((r) => r.value === params.get('range')) ? (params.get('range') as Range) : '7d'
  const filters = {
    range,
    all: params.get('all') === '1',
    notify: params.get('notify') === '1',
    verdict: params.get('verdict') ?? '',
    severity: params.get('severity') ?? '',
    detector: params.get('detector') ?? '',
    signal: params.get('signal') ?? '',
    q: params.get('q') ?? '',
  }
  const set = (key: keyof typeof filters, value: string | boolean) => {
    setParams(
      (prev) => {
        const next = new URLSearchParams(prev)
        const v = typeof value === 'boolean' ? (value ? '1' : '') : value
        if (v === '' || (key === 'range' && v === '7d')) next.delete(key)
        else next.set(key, v)
        return next
      },
      { replace: true },
    )
  }
  return { filters, set }
}

function matches(f: Finding, filters: ReturnType<typeof useFilters>['filters']): boolean {
  if (!filters.all && f.feedback) return false
  if (filters.notify && !(f.would_notify || f.notified)) return false
  if (filters.verdict && f.verdict.verdict !== filters.verdict) return false
  if (filters.severity && f.verdict.severity !== filters.severity) return false
  if (filters.detector && !f.detectors?.includes(filters.detector)) return false
  if (filters.signal && !f.signal_names?.includes(filters.signal)) return false
  if (filters.q) {
    const q = filters.q.toLowerCase()
    const text = `${f.verdict.title} ${entityPairs(f.entity).join(' ')} ${f.short_id}`.toLowerCase()
    if (!text.includes(q)) return false
  }
  return true
}

export default function FindingsPage() {
  const { filters, set } = useFilters()
  const findings = useFindings(filters.range)
  const settings = useSettings()
  const tz = useTimezone()
  const now = useNow()
  const navigate = useNavigate()
  const search = useRef<HTMLInputElement>(null)
  const [selected, setSelected] = useState(0)
  const [limit, setLimit] = useState(pageRows)
  useTitle('Findings')

  const all = useMemo(() => findings.data ?? [], [findings.data])
  const matching = useMemo(() => all.filter((f) => matches(f, filters)), [all, filters])
  const shown = matching.slice(0, limit)
  const detectors = [...new Set(all.flatMap((f) => f.detectors ?? []))].sort()
  const signalNames = [...new Set(all.flatMap((f) => f.signal_names ?? []))].sort()
  const unreviewed = all.filter((f) => !f.feedback).length
  const wouldNotify = all.filter((f) => f.would_notify || f.notified).length
  const current = Math.min(selected, Math.max(shown.length - 1, 0))

  const open = (f: Finding | undefined) => f && navigate(`/findings/${f.short_id}`)
  useHotkeys({
    j: () => setSelected(Math.min(current + 1, shown.length - 1)),
    k: () => setSelected(Math.max(current - 1, 0)),
    ArrowDown: () => setSelected(Math.min(current + 1, shown.length - 1)),
    ArrowUp: () => setSelected(Math.max(current - 1, 0)),
    Enter: () => open(shown[current]),
    '/': () => search.current?.focus(),
    Escape: () => search.current?.blur(),
  })

  return (
    <div>
      <div className="mb-4 flex flex-wrap items-baseline gap-x-6 gap-y-2">
        <h1 className="text-lg font-semibold text-zinc-50">Findings</h1>
        {findings.data && (
          <p className="text-zinc-400">
            <span className={unreviewed ? 'font-medium text-violet-300' : ''}>{unreviewed} unreviewed</span>
            {' · '}
            {all.length} in {ranges.find((r) => r.value === filters.range)?.label}
            {' · '}
            {wouldNotify} would notify
          </p>
        )}
      </div>

      <div className="mb-3 flex flex-wrap items-center gap-2">
        <div className="inline-flex rounded-md bg-zinc-900 p-0.5 ring-1 ring-zinc-800">
          {ranges.map((r) => (
            <button
              key={r.value}
              onClick={() => set('range', r.value)}
              className={`rounded px-2.5 py-1 text-xs font-medium ${
                filters.range === r.value ? 'bg-zinc-700 text-zinc-50' : 'text-zinc-400 hover:text-zinc-200'
              }`}
            >
              {r.label}
            </button>
          ))}
        </div>
        <button
          onClick={() => set('all', !filters.all)}
          aria-pressed={!filters.all}
          className={`rounded-md px-2.5 py-1 text-xs font-medium ring-1 ${
            filters.all
              ? 'text-zinc-400 ring-zinc-800 hover:text-zinc-200'
              : 'bg-violet-500/15 text-violet-200 ring-violet-500/40'
          }`}
        >
          Unreviewed only
        </button>
        <button
          onClick={() => set('notify', !filters.notify)}
          aria-pressed={filters.notify}
          className={`rounded-md px-2.5 py-1 text-xs font-medium ring-1 ${
            filters.notify
              ? 'bg-violet-500/15 text-violet-200 ring-violet-500/40'
              : 'text-zinc-400 ring-zinc-800 hover:text-zinc-200'
          }`}
        >
          Would notify
        </button>
        <Select value={filters.verdict} onChange={(v) => set('verdict', v)} all="Any verdict" options={verdicts} />
        <Select value={filters.severity} onChange={(v) => set('severity', v)} all="Any severity" options={severities} />
        <Select value={filters.detector} onChange={(v) => set('detector', v)} all="Any detector" options={detectors} />
        <Select value={filters.signal} onChange={(v) => set('signal', v)} all="Any signal" options={signalNames} />
        <div className="relative w-full sm:ml-auto sm:w-72">
          <input
            ref={search}
            value={filters.q}
            onChange={(e) => set('q', e.target.value)}
            placeholder="Search titles, entities, IDs"
            className="w-full rounded-md bg-zinc-900 py-1 pr-8 pl-2.5 text-xs text-zinc-200 ring-1 ring-zinc-800 placeholder:text-zinc-600 focus:ring-violet-500/60 focus:outline-none"
          />
          <span className="absolute top-1 right-2">
            <Kbd>/</Kbd>
          </span>
        </div>
      </div>

      {findings.isPending && <Loading what="findings" />}
      {findings.isError && <ErrorBox error={findings.error} what="the findings" />}
      {findings.data && shown.length === 0 && (
        <div className="rounded-lg border border-dashed border-zinc-800 px-4 py-12 text-center text-zinc-400">
          {all.length === 0 ? (
            <Empty
              triage={settings.data?.triage ?? true}
              range={ranges.find((r) => r.value === filters.range)?.label}
            />
          ) : !filters.all && unreviewed === 0 ? (
            <>
              All caught up: every finding in this range has feedback.{' '}
              <button onClick={() => set('all', true)} className="text-indigo-300 hover:text-indigo-200">
                Show reviewed
              </button>
            </>
          ) : (
            'No findings match.'
          )}
        </div>
      )}
      {shown.length > 0 && (
        <div className="overflow-hidden rounded-lg border border-zinc-800">
          {/* On a narrow screen only the start and the finding keep columns; its badges go under its title. */}
          <table className="w-full table-fixed text-left">
            <thead className="bg-zinc-900 text-xs text-zinc-500">
              <tr>
                <th className="w-28 px-3 py-2 font-medium md:w-36">Started</th>
                <th className="hidden w-24 px-3 py-2 font-medium md:table-cell">Severity</th>
                <th className="hidden w-28 px-3 py-2 font-medium md:table-cell">Verdict</th>
                <th className="px-3 py-2 font-medium">Finding</th>
                <th className="hidden w-28 px-3 py-2 font-medium md:table-cell">Confidence</th>
                <th className="hidden w-28 px-3 py-2 font-medium md:table-cell">Notify</th>
                <th className="hidden w-28 px-3 py-2 font-medium md:table-cell">Feedback</th>
              </tr>
            </thead>
            {byDay(shown, (f) => f.start, tz, now).map((g) => (
              <tbody key={g.day} className="divide-y divide-zinc-800/70 border-t border-zinc-800">
                <DayHeader label={g.label} rows={g.rows} />
                {g.rows.map((f) => {
                  const i = shown.indexOf(f)
                  return (
                    <Row
                      key={f.id}
                      finding={f}
                      selected={i === current}
                      onSelect={() => setSelected(i)}
                      tz={tz}
                      now={now}
                      shadow={settings.data?.shadow ?? true}
                    />
                  )
                })}
              </tbody>
            ))}
          </table>
        </div>
      )}
      {matching.length > shown.length && (
        <button
          onClick={() => setLimit(limit + pageRows)}
          className="mt-3 w-full rounded-md py-2 text-xs text-zinc-400 ring-1 ring-zinc-800 hover:text-zinc-200"
        >
          Show {Math.min(pageRows, matching.length - shown.length)} more of the {matching.length - shown.length} left
        </button>
      )}
      {shown.length > 0 && (
        <p className="mt-3 flex gap-4 text-xs text-zinc-600">
          <span>
            <Kbd>j</Kbd> <Kbd>k</Kbd> move
          </span>
          <span>
            <Kbd>Enter</Kbd> open
          </span>
          <span>
            <Kbd>/</Kbd> search
          </span>
        </p>
      )}
    </div>
  )
}

/** A day's heading row in the list: the day, its findings, and how many were anomalies or would notify. */
function DayHeader({ label, rows }: { label: string; rows: Finding[] }) {
  // It spans the columns there are: the hidden ones would otherwise still take room in a fixed table.
  const wide = useWide()
  const anomalies = rows.filter((f) => f.verdict.verdict === 'anomaly').length
  const notify = rows.filter((f) => f.would_notify || f.notified).length
  return (
    <tr className="bg-zinc-900/70">
      <th colSpan={wide ? 7 : 2} className="px-3 py-1.5 text-left text-xs font-medium text-zinc-400">
        <span className="text-zinc-200">{label}</span>
        <span className="font-normal">
          {' · '}
          {rows.length} {rows.length === 1 ? 'finding' : 'findings'}
          {anomalies > 0 && ` · ${anomalies} ${anomalies === 1 ? 'anomaly' : 'anomalies'}`}
          {notify > 0 && ` · ${notify} would notify`}
        </span>
      </th>
    </tr>
  )
}

/** What an empty list means: no LLM to judge candidates, or nothing found yet. */
function Empty({ triage, range }: { triage: boolean; range?: string }) {
  if (!triage)
    return (
      <p className="mx-auto max-w-xl">
        Without an <code className="font-mono text-zinc-300">llm</code> section in the configuration, candidates aren’t
        triaged, so they get no findings. The{' '}
        <Link to="/candidates" className="text-indigo-300 hover:text-indigo-200">
          Candidates
        </Link>{' '}
        page lists what detection found.
      </p>
    )
  return (
    <p className="mx-auto max-w-xl">
      No findings in the last {range}. Detective evaluates every minute: a candidate opens when something changes
      against its baseline, and gets a finding once the LLM has judged it. The{' '}
      <Link to="/candidates" className="text-indigo-300 hover:text-indigo-200">
        Candidates
      </Link>{' '}
      page shows what detection found.
    </p>
  )
}

function Row({
  finding: f,
  selected,
  onSelect,
  tz,
  now,
  shadow,
}: {
  finding: Finding
  selected: boolean
  onSelect: () => void
  tz: string
  now: number
  shadow: boolean
}) {
  const end = f.end ? new Date(f.end).getTime() : now
  const href = `/findings/${f.short_id}`
  return (
    <tr
      onMouseEnter={onSelect}
      className={`group relative cursor-pointer ${selected ? 'bg-zinc-900' : 'bg-zinc-950'} hover:bg-zinc-900`}
    >
      <td className="px-3 py-2 align-top">
        {selected && (
          <span className="absolute inset-y-0 left-0 w-0.5 bg-gradient-to-b from-indigo-400 to-violet-400" />
        )}
        <Link to={href} className="block text-zinc-200 after:absolute after:inset-0" title={formatFull(f.start, tz)}>
          {formatShort(f.start, tz)}
        </Link>
        <span className="text-xs text-zinc-500">
          {f.end ? (
            formatDuration(end - new Date(f.start).getTime())
          ) : (
            <span className="inline-flex items-center gap-1 text-violet-300">
              <span className="size-1.5 animate-pulse rounded-full bg-violet-400" />
              ongoing
            </span>
          )}
        </span>
      </td>
      <td className="hidden px-3 py-2 align-top md:table-cell">
        <SeverityBadge severity={f.verdict.severity} />
      </td>
      <td className="hidden px-3 py-2 align-top md:table-cell">
        <VerdictBadge verdict={f.verdict.verdict} />
      </td>
      <td className="px-3 py-2 align-top">
        <p className="font-medium text-zinc-100 group-hover:text-white md:truncate" title={f.verdict.title}>
          {(f.judgement ?? 1) > 1 && (
            <span
              className="mr-1.5 text-xs font-normal text-amber-300/90"
              title="Judged again after its verdict, as signals joined or its alert kept firing"
            >
              judged {f.judgement}×
            </span>
          )}
          {f.verdict.title}
        </p>
        <p className="truncate font-mono text-xs text-zinc-500">{entityPairs(f.entity).join('  ')}</p>
        <div className="mt-1 flex flex-wrap items-center gap-1.5 md:hidden">
          <SeverityBadge severity={f.verdict.severity} />
          <VerdictBadge verdict={f.verdict.verdict} />
          <NotifyMark notified={f.notified} wouldNotify={f.would_notify} shadow={shadow} suppressed={f.suppressed} />
          {f.feedback && <FeedbackBadge feedback={f.feedback} />}
        </div>
      </td>
      <td className="hidden px-3 py-2 align-top md:table-cell">
        <ConfidenceMeter confidence={f.verdict.confidence} />
      </td>
      <td className="hidden px-3 py-2 align-top md:table-cell">
        <NotifyMark notified={f.notified} wouldNotify={f.would_notify} shadow={shadow} suppressed={f.suppressed} />
      </td>
      <td className="hidden px-3 py-2 align-top md:table-cell">
        {f.feedback ? <FeedbackBadge feedback={f.feedback} /> : <span className="text-xs text-zinc-600">—</span>}
      </td>
    </tr>
  )
}

function Select({
  value,
  onChange,
  all,
  options,
}: {
  value: string
  onChange: (v: string) => void
  all: string
  options: string[]
}) {
  return (
    <select
      value={value}
      onChange={(e) => onChange(e.target.value)}
      aria-label={all}
      className={`rounded-md bg-zinc-900 px-2 py-1 text-xs ring-1 ring-zinc-800 focus:outline-none ${
        value ? 'text-zinc-100' : 'text-zinc-400'
      }`}
    >
      <option value="">{all}</option>
      {options.map((o) => (
        <option key={o} value={o}>
          {o}
        </option>
      ))}
    </select>
  )
}
