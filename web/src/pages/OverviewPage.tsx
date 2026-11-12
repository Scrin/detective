import type { ReactNode } from 'react'
import { Link, useSearchParams } from 'react-router'
import { useAllFindings } from '../api/queries'
import type { Feedback } from '../api/types'
import { feedbackLabels } from '../components/badges'
import { ColumnChart, type Series } from '../components/ColumnChart'
import { ErrorBox, Loading, Panel } from '../components/ui'
import { formatDay } from '../lib/format'
import { useTimezone } from '../lib/hooks'
import { labelledGoal, overview, perDayBar, prompts, usefulBar, type Period } from '../lib/overview'

const verdictSeries: Series[] = [
  { key: 'anomaly', label: 'anomaly', color: 'var(--chart-anomaly)' },
  { key: 'expected', label: 'expected', color: 'var(--chart-expected)' },
  { key: 'inconclusive', label: 'inconclusive or untriaged', color: 'var(--chart-inconclusive)' },
]
const notifySeries: Series[] = [{ key: 'notify', label: 'would notify', color: 'var(--chart-notify)' }]

/** The period, in the URL so it can be bookmarked: the whole run, the last 7 days or since a day; and a prompt. */
function usePeriod(tz: string, now: Date) {
  const [params, setParams] = useSearchParams()
  const last7 = new Date(now.getTime() - 6 * 86_400_000)
  const sinceParam = params.get('since') ?? ''
  const mode = params.get('period') === '7d' ? '7d' : sinceParam ? 'since' : 'all'
  const period: Period = {
    since: mode === '7d' ? dayIn(last7, tz) : mode === 'since' ? sinceParam : undefined,
    prompt: params.get('prompt') || undefined,
  }
  const set = (changes: Record<string, string>) =>
    setParams(
      (prev) => {
        const next = new URLSearchParams(prev)
        for (const [k, v] of Object.entries(changes)) {
          if (v) next.set(k, v)
          else next.delete(k)
        }
        return next
      },
      { replace: true },
    )
  return { mode, period, set }
}

const dayIn = (t: Date, tz: string) =>
  new Intl.DateTimeFormat('en-CA', { timeZone: tz, year: 'numeric', month: '2-digit', day: '2-digit' }).format(t)

const percent = (v: number) => `${Math.round(v * 100)}%`
const perDay = (v: number) => (v < 10 ? v.toFixed(1) : String(Math.round(v)))
const dayName = (d: string) => formatDay(`${d}T12:00:00Z`, 'UTC')

export default function OverviewPage() {
  const tz = useTimezone()
  const findings = useAllFindings()
  const now = new Date()
  const { mode, period, set } = usePeriod(tz, now)

  if (findings.isPending) return <Loading what="findings" />
  if (findings.isError) return <ErrorBox error={findings.error} what="the findings" />

  const o = overview(findings.data, period, tz, now)
  const versions = prompts(findings.data)
  const periodButton = (value: 'all' | '7d', label: string) => (
    <button
      onClick={() => set({ period: value === '7d' ? '7d' : '', since: '' })}
      className={`rounded px-2.5 py-1 text-xs font-medium ${
        mode === value ? 'bg-zinc-700 text-zinc-50' : 'text-zinc-400 hover:text-zinc-200'
      }`}
    >
      {label}
    </button>
  )

  return (
    <div>
      <div className="mb-4 flex flex-wrap items-baseline gap-x-6 gap-y-2">
        <h1 className="text-lg font-semibold text-zinc-50">Overview</h1>
        <p className="text-zinc-400">
          {o.findings.length} {o.findings.length === 1 ? 'finding' : 'findings'} from{' '}
          {formatDay(o.from.toISOString(), tz)}, against the shadow run’s success bar (D5)
        </p>
      </div>

      <div className="mb-4 flex flex-wrap items-center gap-2">
        <div className="inline-flex rounded-md bg-zinc-900 p-0.5 ring-1 ring-zinc-800">
          {periodButton('all', 'Whole run')}
          {periodButton('7d', 'Last 7 days')}
        </div>
        <label className="flex items-center gap-1.5 text-xs text-zinc-400">
          since
          <input
            type="date"
            value={mode === 'since' ? (period.since ?? '') : ''}
            onChange={(e) => set({ since: e.target.value, period: '' })}
            className={`rounded-md bg-zinc-900 px-2 py-0.5 text-xs [color-scheme:dark] ring-1 ring-zinc-800 focus:outline-none ${
              mode === 'since' ? 'text-zinc-100' : 'text-zinc-500'
            }`}
          />
        </label>
        <select
          value={period.prompt ?? ''}
          onChange={(e) => set({ prompt: e.target.value })}
          className={`rounded-md bg-zinc-900 px-2 py-1 text-xs ring-1 ring-zinc-800 focus:outline-none ${
            period.prompt ? 'text-zinc-100' : 'text-zinc-400'
          }`}
          aria-label="Prompt version"
        >
          <option value="">Every prompt version</option>
          {versions.map((v) => (
            <option key={v.prompt} value={v.prompt}>
              {v.prompt} ({v.count})
            </option>
          ))}
        </select>
        {versions.length > 1 && !period.prompt && (
          <span className="text-xs text-zinc-500">
            Triage changed between prompt versions: compare them one at a time.
          </span>
        )}
      </div>

      <div className="mb-4 grid gap-3 sm:grid-cols-2 xl:grid-cols-4">
        <Tile
          label="Useful, of those that would notify"
          value={o.usefulShare === undefined ? '—' : percent(o.usefulShare)}
          detail={`${o.notifyUseful} of ${o.notifyReviewed} reviewed`}
          bar={`at least ${percent(usefulBar)}`}
          met={o.usefulShare === undefined ? undefined : o.usefulShare >= usefulBar}
        />
        <Tile
          label="Would notify, a day"
          value={perDay(o.perDay)}
          detail={`${o.notify} in ${o.days < 2 ? '1 day' : `${Math.round(o.days)} days`}${
            o.worstDay ? `; busiest ${dayName(o.worstDay.day)}, ${o.worstDay.notify}` : ''
          }`}
          bar={`at most ${perDayBar}`}
          met={o.perDay <= perDayBar}
        />
        <Tile
          label="Still to review"
          value={String(o.toReview)}
          detail={
            o.toReview ? (
              <Link to="/?notify=1&range=30d" className="text-indigo-300 hover:text-indigo-200">
                Review the findings that would notify
              </Link>
            ) : (
              'every finding that would notify has feedback'
            )
          }
          bar="D5 needs a verdict on each"
          met={o.toReview === 0}
        />
        <Tile
          label="Labelled cases"
          value={`${o.labelled}`}
          detail={<Meter value={o.labelled} of={labelledGoal} />}
          bar={`M3 needs ${labelledGoal}`}
          met={o.labelled >= labelledGoal ? true : undefined}
        />
      </div>

      <div className="mb-4 grid gap-3 lg:grid-cols-2">
        <Panel title="Would notify, a day">
          <ColumnChart
            title="Findings that would notify, a day"
            columns={o.daily.map((d) => ({ day: d.day, values: { notify: d.notify } }))}
            series={notifySeries}
            limit={{ value: perDayBar, label: `D5: at most ${perDayBar} a day on average` }}
          />
        </Panel>
        <Panel title="Findings a day, by verdict">
          <ColumnChart
            title="Findings a day, by verdict"
            columns={o.daily.map((d) => ({ day: d.day, values: { ...d.findings } }))}
            series={verdictSeries}
          />
        </Panel>
      </div>

      <Panel title="Feedback">
        <table className="w-full max-w-xl text-left tabular-nums">
          <thead className="text-xs text-zinc-500">
            <tr>
              <th className="py-1 pr-6 font-medium" />
              <th className="py-1 pr-6 text-right font-medium">All findings</th>
              <th className="py-1 text-right font-medium">Would notify</th>
            </tr>
          </thead>
          <tbody>
            {(['useful', 'noise', 'wrong-cause'] as Feedback[]).map((fb) => (
              <tr key={fb} className="border-t border-zinc-800/70">
                <td className="py-1.5 pr-6 text-zinc-300">{feedbackLabels[fb]}</td>
                <td className="py-1.5 pr-6 text-right text-zinc-100">{o.feedback[fb].all}</td>
                <td className="py-1.5 text-right text-zinc-100">{o.feedback[fb].notify}</td>
              </tr>
            ))}
            <tr className="border-t border-zinc-800/70">
              <td className="py-1.5 pr-6 text-zinc-500">No feedback yet</td>
              <td className="py-1.5 pr-6 text-right text-zinc-400">{o.feedback.none.all}</td>
              <td className="py-1.5 text-right text-zinc-400">{o.feedback.none.notify}</td>
            </tr>
          </tbody>
        </table>
      </Panel>
    </div>
  )
}

/** A headline number with what it's measured against, and whether it meets that: a mark and a word, never colour alone. */
function Tile({
  label,
  value,
  detail,
  bar,
  met,
}: {
  label: string
  value: string
  detail: ReactNode
  bar: string
  met?: boolean
}) {
  return (
    <section className="rounded-lg border border-zinc-800 bg-zinc-900/60 px-4 py-3">
      <h2 className="text-xs text-zinc-400">{label}</h2>
      <p className="mt-1 text-3xl font-semibold text-zinc-50">{value}</p>
      <div className="mt-1 text-xs text-zinc-400">{detail}</div>
      <p className="mt-2 flex items-center gap-1.5 text-xs text-zinc-500">
        {met !== undefined && (
          <svg viewBox="0 0 16 16" className="size-3.5 shrink-0" aria-hidden>
            <circle cx="8" cy="8" r="8" fill={met ? 'var(--status-good)' : 'var(--status-critical)'} />
            <path
              d={met ? 'M4.5 8.2l2.3 2.3 4.7-4.8' : 'M5.5 5.5l5 5m0-5l-5 5'}
              stroke="white"
              strokeWidth="1.8"
              strokeLinecap="round"
              strokeLinejoin="round"
              fill="none"
            />
          </svg>
        )}
        <span>
          {bar}
          {met !== undefined && <span className="text-zinc-300">{met ? ': met' : ': not met'}</span>}
        </span>
      </p>
    </section>
  )
}

/** How far value is towards of: the fill in the accent, the track a darker step of the same hue. */
function Meter({ value, of }: { value: number; of: number }) {
  return (
    <span className="flex items-center gap-2">
      <span
        className="h-1.5 flex-1 overflow-hidden rounded-full bg-violet-500/20"
        role="meter"
        aria-valuenow={value}
        aria-valuemin={0}
        aria-valuemax={of}
        aria-label={`${value} of ${of} labelled`}
      >
        <span
          className="block h-full rounded-full bg-violet-400"
          style={{ width: `${Math.min(100, (value / of) * 100)}%` }}
        />
      </span>
      <span>of {of}</span>
    </span>
  )
}
