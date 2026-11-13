import { useMemo, useRef, useState } from 'react'
import { Link, useNavigate, useSearchParams } from 'react-router'
import { ranges, useFindings, useSettings, type Range } from '../api/queries'
import type { Finding, Severity, VerdictName } from '../api/types'
import { ConfidenceMeter, FeedbackBadge, NotifyMark, SeverityBadge, VerdictBadge } from '../components/badges'
import { ErrorBox, Kbd, Loading } from '../components/ui'
import { entityPairs, formatDuration, formatFull, formatShort } from '../lib/format'
import { useHotkeys, useNow, useTimezone } from '../lib/hooks'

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

  const all = useMemo(() => findings.data ?? [], [findings.data])
  const shown = useMemo(() => all.filter((f) => matches(f, filters)), [all, filters])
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
        <div className="relative ml-auto w-72">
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
        <div className="rounded-lg border border-dashed border-zinc-800 py-12 text-center text-zinc-400">
          {!filters.all && all.length > 0 && unreviewed === 0 ? (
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
          <table className="w-full table-fixed text-left">
            <thead className="bg-zinc-900 text-xs text-zinc-500">
              <tr>
                <th className="w-36 px-3 py-2 font-medium">Started</th>
                <th className="w-24 px-3 py-2 font-medium">Severity</th>
                <th className="w-28 px-3 py-2 font-medium">Verdict</th>
                <th className="px-3 py-2 font-medium">Finding</th>
                <th className="w-28 px-3 py-2 font-medium">Confidence</th>
                <th className="w-28 px-3 py-2 font-medium">Notify</th>
                <th className="w-28 px-3 py-2 font-medium">Feedback</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-zinc-800/70">
              {shown.map((f, i) => (
                <Row
                  key={f.id}
                  finding={f}
                  selected={i === current}
                  onSelect={() => setSelected(i)}
                  tz={tz}
                  now={now}
                  shadow={settings.data?.shadow ?? true}
                />
              ))}
            </tbody>
          </table>
        </div>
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
      <td className="px-3 py-2 align-top">
        <SeverityBadge severity={f.verdict.severity} />
      </td>
      <td className="px-3 py-2 align-top">
        <VerdictBadge verdict={f.verdict.verdict} />
      </td>
      <td className="px-3 py-2 align-top">
        <p className="truncate font-medium text-zinc-100 group-hover:text-white" title={f.verdict.title}>
          {(f.judgement ?? 1) > 1 && (
            <span
              className="mr-1.5 text-xs font-normal text-amber-300/90"
              title="Signals joined after its verdict, so it was judged again"
            >
              judged {f.judgement}×
            </span>
          )}
          {f.verdict.title}
        </p>
        <p className="truncate font-mono text-xs text-zinc-500">{entityPairs(f.entity).join('  ')}</p>
      </td>
      <td className="px-3 py-2 align-top">
        <ConfidenceMeter confidence={f.verdict.confidence} />
      </td>
      <td className="px-3 py-2 align-top">
        <NotifyMark notified={f.notified} wouldNotify={f.would_notify} shadow={shadow} />
      </td>
      <td className="px-3 py-2 align-top">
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
