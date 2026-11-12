import { useMemo, useRef, useState } from 'react'
import { Link, useNavigate, useSearchParams } from 'react-router'
import { ranges, useCandidates, type Range } from '../api/queries'
import type { CandidateItem } from '../api/types'
import { SeverityBadge, TriageMark } from '../components/badges'
import { ErrorBox, Kbd, Loading } from '../components/ui'
import { entityPairs, formatDuration, formatFull, formatShort } from '../lib/format'
import { useHotkeys, useNow, useTimezone } from '../lib/hooks'

// Every candidate Detective's correlation opened, triaged or not: what detection found, before the LLM's judgement.
// A candidate merged into another isn't stored, so it isn't here; the one it merged into holds its signals.

/** The list's filters, in the URL like the findings list's. */
function useFilters() {
  const [params, setParams] = useSearchParams()
  const range = ranges.some((r) => r.value === params.get('range')) ? (params.get('range') as Range) : '7d'
  const filters = { range, untriaged: params.get('untriaged') === '1', q: params.get('q') ?? '' }
  const set = (key: keyof typeof filters, value: string | boolean) =>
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
  return { filters, set }
}

function matches(c: CandidateItem, filters: ReturnType<typeof useFilters>['filters']): boolean {
  if (filters.untriaged && c.triage === 'done') return false
  if (filters.q) {
    const q = filters.q.toLowerCase()
    const text = `${c.title} ${entityPairs(c.entity).join(' ')} ${c.short_id} ${c.detectors.join(' ')}`.toLowerCase()
    if (!text.includes(q)) return false
  }
  return true
}

export default function CandidatesPage() {
  const { filters, set } = useFilters()
  const candidates = useCandidates(filters.range)
  const tz = useTimezone()
  const now = useNow()
  const navigate = useNavigate()
  const search = useRef<HTMLInputElement>(null)
  const [selected, setSelected] = useState(0)

  const all = useMemo(() => candidates.data ?? [], [candidates.data])
  const shown = useMemo(() => all.filter((c) => matches(c, filters)), [all, filters])
  const withoutFinding = all.filter((c) => c.triage !== 'done').length
  const waiting = all.filter((c) => c.triage === 'waiting').length
  const current = Math.min(selected, Math.max(shown.length - 1, 0))

  const open = (c: CandidateItem | undefined) => c && navigate(`/candidates/${c.short_id}`)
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
        <h1 className="text-lg font-semibold text-zinc-50">Candidates</h1>
        {candidates.data && (
          <p className="text-zinc-400">
            {all.length} in {ranges.find((r) => r.value === filters.range)?.label}
            {' · '}
            {withoutFinding} without a finding
            {waiting > 0 && (
              <>
                {' · '}
                <span className="font-medium text-violet-300">{waiting} waiting for triage</span>
              </>
            )}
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
          onClick={() => set('untriaged', !filters.untriaged)}
          aria-pressed={filters.untriaged}
          className={`rounded-md px-2.5 py-1 text-xs font-medium ring-1 ${
            filters.untriaged
              ? 'bg-violet-500/15 text-violet-200 ring-violet-500/40'
              : 'text-zinc-400 ring-zinc-800 hover:text-zinc-200'
          }`}
        >
          Without a finding
        </button>
        <div className="relative ml-auto w-72">
          <input
            ref={search}
            value={filters.q}
            onChange={(e) => set('q', e.target.value)}
            placeholder="Search titles, entities, detectors, IDs"
            className="w-full rounded-md bg-zinc-900 py-1 pr-8 pl-2.5 text-xs text-zinc-200 ring-1 ring-zinc-800 placeholder:text-zinc-600 focus:ring-violet-500/60 focus:outline-none"
          />
          <span className="absolute top-1 right-2">
            <Kbd>/</Kbd>
          </span>
        </div>
      </div>

      {candidates.isPending && <Loading what="candidates" />}
      {candidates.isError && <ErrorBox error={candidates.error} what="the candidates" />}
      {candidates.data && shown.length === 0 && (
        <div className="rounded-lg border border-dashed border-zinc-800 py-12 text-center text-zinc-400">
          {filters.untriaged && all.length > 0
            ? 'Every candidate in this range has a finding.'
            : 'No candidates match.'}
        </div>
      )}
      {shown.length > 0 && (
        <div className="overflow-hidden rounded-lg border border-zinc-800">
          <table className="w-full table-fixed text-left">
            <thead className="bg-zinc-900 text-xs text-zinc-500">
              <tr>
                <th className="w-36 px-3 py-2 font-medium">Started</th>
                <th className="px-3 py-2 font-medium">Candidate</th>
                <th className="w-48 px-3 py-2 font-medium">Signals</th>
                <th className="w-44 px-3 py-2 font-medium">Triage</th>
              </tr>
            </thead>
            <tbody className="divide-y divide-zinc-800/70">
              {shown.map((c, i) => (
                <Row
                  key={c.id}
                  candidate={c}
                  selected={i === current}
                  onSelect={() => setSelected(i)}
                  tz={tz}
                  now={now}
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
  candidate: c,
  selected,
  onSelect,
  tz,
  now,
}: {
  candidate: CandidateItem
  selected: boolean
  onSelect: () => void
  tz: string
  now: number
}) {
  const end = c.end ? new Date(c.end).getTime() : now
  return (
    <tr
      onMouseEnter={onSelect}
      className={`group relative cursor-pointer ${selected ? 'bg-zinc-900' : 'bg-zinc-950'} hover:bg-zinc-900`}
    >
      <td className="px-3 py-2 align-top">
        {selected && (
          <span className="absolute inset-y-0 left-0 w-0.5 bg-gradient-to-b from-indigo-400 to-violet-400" />
        )}
        <Link
          to={`/candidates/${c.short_id}`}
          className="block text-zinc-200 after:absolute after:inset-0"
          title={formatFull(c.start, tz)}
        >
          {formatShort(c.start, tz)}
        </Link>
        <span className="text-xs text-zinc-500">
          {c.end ? (
            formatDuration(end - new Date(c.start).getTime())
          ) : (
            <span className="inline-flex items-center gap-1 text-violet-300">
              <span className="size-1.5 animate-pulse rounded-full bg-violet-400" />
              open
            </span>
          )}
        </span>
      </td>
      <td className="px-3 py-2 align-top">
        <p className="flex items-center gap-2">
          <span className="truncate font-medium text-zinc-100 group-hover:text-white" title={c.title}>
            {c.title}
          </span>
          {c.critical && <SeverityBadge severity="critical" />}
        </p>
        <p className="truncate font-mono text-xs text-zinc-500">{entityPairs(c.entity).join('  ')}</p>
      </td>
      <td className="px-3 py-2 align-top">
        <p className="text-zinc-300">
          {c.signals} {c.signals === 1 ? 'signal' : 'signals'}
        </p>
        <p className="truncate text-xs text-zinc-500" title={c.detectors.join(', ')}>
          {c.detectors.join(', ')}
        </p>
      </td>
      <td className="px-3 py-2 align-top">
        <TriageMark triage={c.triage} finding={c.finding} />
      </td>
    </tr>
  )
}
