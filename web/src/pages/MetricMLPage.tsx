import { useMemo, useState } from 'react'
import { Link, useSearchParams } from 'react-router'
import { ApiError } from '../api/client'
import { useJury, useMetricML, useWall } from '../api/queries'
import { displayKey, useDisplayStream } from '../api/stream'
import type { AnomalousRow, FamilyRecent, FamilyRow, MetricMLOverview } from '../api/types'
import Jury from '../components/Jury'
import LedWall from '../components/LedWall'
import WallControls from '../components/WallControls'
import { LineChart, type Point } from '../components/LineChart'
import { ErrorBox, Loading, Panel } from '../components/ui'
import { formatBytes, formatClock, formatNumber, formatShort } from '../lib/format'
import { useShownDisplay, useTimezone, useTitle, useWallDisplay } from '../lib/hooks'
import { shortName } from '../lib/names'
import Spark from '../components/Spark'
import { seriesLink } from '../lib/series'

// The learned models of metric series: how they stand, every family and how often its series stand out, the series
// anomalous now, and the live displays.

const tabs = [
  { key: 'overview', label: 'Overview' },
  { key: 'families', label: 'Families' },
  { key: 'anomalous', label: 'Anomalous now' },
  { key: 'displays', label: 'Displays' },
] as const

type Tab = (typeof tabs)[number]['key']

const percent = (n: number, of: number) => (of > 0 ? `${((100 * n) / of).toFixed(of >= 1000 ? 2 : 1)}%` : '–')

function Tile({
  label,
  value,
  note,
  tone = 'text-zinc-50',
}: {
  label: string
  value: string
  note?: string
  tone?: string
}) {
  return (
    <div className="rounded-lg bg-zinc-900/60 px-3 py-2 ring-1 ring-zinc-800">
      <div className="text-xs text-zinc-500">{label}</div>
      <div className={`font-mono text-xl tabular-nums ${tone}`}>{value}</div>
      {note && <div className="text-[11px] text-zinc-500">{note}</div>}
    </div>
  )
}

const stateOrder: { key: string; label: string; colour: string }[] = [
  { key: 'calm', label: 'calm', colour: '#3f4a6b' },
  { key: 'kmeans', label: 'shape', colour: '#f59e0b' },
  { key: 'level', label: 'level', colour: '#d946ef' },
  { key: 'both', label: 'both', colour: '#f43f5e' },
  { key: 'constant', label: 'constant', colour: '#1e3a8a' },
  { key: 'warming', label: 'warming up', colour: '#52525b' },
  { key: 'stale', label: 'no sample lately', colour: '#27272a' },
]

function States({ states }: { states: Record<string, number> }) {
  const total = Object.values(states).reduce((a, b) => a + b, 0)
  return (
    <div>
      <div className="flex h-3 overflow-hidden rounded-full bg-zinc-800" role="img" aria-label="series by state">
        {stateOrder.map((s) =>
          states[s.key] ? (
            <div
              key={s.key}
              style={{ width: `${(100 * states[s.key]!) / total}%`, background: s.colour }}
              className="border-r-2 border-zinc-950 last:border-0"
            />
          ) : null,
        )}
      </div>
      <ul className="mt-2 flex flex-wrap gap-x-4 gap-y-1 text-xs text-zinc-400">
        {stateOrder.map((s) => (
          <li key={s.key} className="flex items-center gap-1.5">
            <span className="size-2 rounded-sm" style={{ background: s.colour }} aria-hidden />
            {s.label} <span className="font-mono text-zinc-200">{formatNumber(states[s.key] ?? 0)}</span>
          </li>
        ))}
      </ul>
    </div>
  )
}

function Overview({ o, tz }: { o: MetricMLOverview; tz: string }) {
  const t = o.totals
  const series = (pick: (p: MetricMLOverview['history'][number]) => number): Point[] =>
    o.history.map((p) => ({ t: Date.parse(p.at), v: pick(p) }))
  return (
    <div className="space-y-4">
      <div className="grid grid-cols-2 gap-3 sm:grid-cols-3 lg:grid-cols-6">
        <Tile label="Series" value={formatNumber(t.series)} note={`${formatNumber(t.skipped)} raw series skipped`} />
        <Tile
          label="Models"
          value={formatNumber(t.models)}
          note={t.series ? `${(t.models / t.series).toFixed(1)} a series` : undefined}
        />
        <Tile
          label="Lit now"
          value={formatNumber(t.lit)}
          tone={t.lit ? 'text-amber-300' : undefined}
          note="newest sample unusual"
        />
        <Tile
          label="Anomalous now"
          value={formatNumber(t.anomalous)}
          tone={t.anomalous ? 'text-rose-300' : undefined}
          note={percent(t.anomalous, t.series) + ' of the series'}
        />
        <Tile
          label="Bits since the start"
          value={percent(t.kmeans + t.level, t.scored)}
          note={`of ${formatNumber(t.scored)} samples`}
        />
        <Tile
          label="Trainings"
          value={formatNumber(t.trained)}
          note={`${formatNumber(t.kept_old)} kept the old, ${formatNumber(t.absorbed)} learned a new normal`}
        />
      </div>
      <Panel title="Series now">
        <States states={o.states} />
        <p className="mt-3 text-xs text-zinc-500">
          Modelled as{' '}
          {Object.entries(o.kinds)
            .sort(([, a], [, b]) => b - a)
            .map(([k, n]) => `${formatNumber(n)} ${k}`)
            .join(', ')}
          {t.retyped > 0 && `; ${formatNumber(t.retyped)} gauges that only rose are modelled as counters' rates`}
          {t.reverted > 0 && `, ${formatNumber(t.reverted)} of them gauges again`}.
        </p>
      </Panel>
      <div className="grid gap-3 sm:grid-cols-2 xl:grid-cols-4">
        <LineChart
          title="Series anomalous"
          points={series((p) => p.anomalous)}
          format={formatNumber}
          color="var(--chart-recurring)"
          tz={tz}
        />
        <LineChart
          title="Series lit"
          points={series((p) => p.lit)}
          format={formatNumber}
          color="var(--chart-new)"
          tz={tz}
        />
        <LineChart
          title="Shape bits an evaluation"
          points={series((p) => p.kmeans)}
          format={formatNumber}
          color="var(--chart-new)"
          tz={tz}
        />
        <LineChart
          title="Level bits an evaluation"
          points={series((p) => p.level)}
          format={formatNumber}
          color="var(--chart-notify)"
          tz={tz}
        />
        <LineChart
          title="Signals open, joining only"
          points={series((p) => p.join)}
          format={formatNumber}
          color="var(--chart-notify)"
          tz={tz}
        />
        <LineChart
          title="Signals open, promoted"
          points={series((p) => p.open)}
          format={formatNumber}
          color="var(--chart-recurring)"
          tz={tz}
        />
        <LineChart title="Trainings an evaluation" points={series((p) => p.trained)} format={formatNumber} tz={tz} />
        <LineChart
          title="Seconds an evaluation"
          points={series((p) => p.seconds)}
          format={(v) => v.toFixed(2)}
          color="var(--chart-neutral)"
          tz={tz}
        />
        <LineChart
          title="Detective's heap"
          points={series((p) => p.heap_bytes)}
          format={formatBytes}
          color="var(--chart-neutral)"
          tz={tz}
        />
      </div>
    </div>
  )
}

/** A family's candidates over the last days, and the feedback on their findings; dashes when it had none. */
function Lately({ r }: { r?: FamilyRecent }) {
  const cell = 'px-2 py-1.5 text-right font-mono tabular-nums'
  if (!r) {
    return (
      <>
        {[0, 1, 2, 3].map((i) => (
          <td key={i} className={`${cell} text-zinc-700`}>
            –
          </td>
        ))}
      </>
    )
  }
  const noise = r.feedback.noise + r.feedback['wrong-cause']
  return (
    <>
      <td className={`${cell} text-zinc-200`}>{formatNumber(r.candidates)}</td>
      <td className={`${cell} ${r.feedback.useful ? 'text-emerald-300' : 'text-zinc-500'}`}>{r.feedback.useful}</td>
      <td className={`${cell} ${noise ? 'text-amber-300' : 'text-zinc-500'}`}>{noise}</td>
      <td className={`${cell} text-zinc-500`}>{r.feedback.none}</td>
    </>
  )
}

type SortKey = 'family' | 'series' | 'anomalous' | 'recent' | 'since' | 'candidates' | 'noise'

function Families({ rows, recent, days }: { rows: FamilyRow[]; recent: FamilyRecent[]; days: number }) {
  const [filter, setFilter] = useState('')
  const [sort, setSort] = useState<SortKey>('recent')
  const byFamily = useMemo(() => new Map(recent.map((r) => [`${r.job}/${r.family}`, r])), [recent])
  const shown = useMemo(() => {
    const f = filter.trim().toLowerCase()
    const rate = (n: number, of: number) => (of > 0 ? n / of : 0)
    const lately = (r: FamilyRow) => byFamily.get(`${r.job}/${r.family}`)
    const by: Record<SortKey, (r: FamilyRow) => number | string> = {
      family: (r) => `${r.job}/${r.family}`,
      series: (r) => -r.series,
      anomalous: (r) => -r.anomalous,
      recent: (r) => -rate(r.recent_kmeans + r.recent_level, r.recent),
      since: (r) => -rate(r.kmeans + r.level, r.samples),
      candidates: (r) => -(lately(r)?.candidates ?? 0),
      noise: (r) => -((lately(r)?.feedback.noise ?? 0) + (lately(r)?.feedback['wrong-cause'] ?? 0)),
    }
    return rows
      .filter((r) => !f || `${r.job} ${r.family}`.toLowerCase().includes(f))
      .sort((a, b) => {
        const x = by[sort](a)
        const y = by[sort](b)
        return x < y ? -1 : x > y ? 1 : 0
      })
  }, [rows, filter, sort, byFamily])
  const head = (key: SortKey, label: string, right = true) => (
    <th className={`px-2 py-1.5 font-medium ${right ? 'text-right' : 'text-left'}`}>
      <button
        type="button"
        onClick={() => setSort(key)}
        className={sort === key ? 'text-zinc-100' : 'text-zinc-500 hover:text-zinc-300'}
      >
        {label}
        {sort === key && ' ↓'}
      </button>
    </th>
  )
  return (
    <div className="space-y-3">
      <input
        type="search"
        value={filter}
        onChange={(e) => setFilter(e.target.value)}
        placeholder="Filter by job or family"
        aria-label="Filter families"
        className="w-72 rounded-md bg-zinc-900 px-3 py-1.5 text-sm text-zinc-200 ring-1 ring-zinc-700 placeholder:text-zinc-600"
      />
      <div className="overflow-x-auto rounded-lg ring-1 ring-zinc-800">
        <table className="w-full text-sm">
          <thead className="bg-zinc-900/80 text-xs">
            <tr>
              {head('family', 'Job and family', false)}
              <th className="px-2 py-1.5 text-left font-medium text-zinc-500">Kind</th>
              {head('series', 'Series')}
              {head('anomalous', 'Anomalous now')}
              {head('recent', 'Bits lately')}
              {head('since', 'Bits since the start')}
              {head('candidates', `Candidates, ${days} d`)}
              <th className="px-2 py-1.5 text-right font-medium text-zinc-500">Useful</th>
              {head('noise', 'Noise')}
              <th className="px-2 py-1.5 text-right font-medium text-zinc-500">Not reviewed</th>
            </tr>
          </thead>
          <tbody className="divide-y divide-zinc-800/80">
            {shown.map((r) => (
              <tr key={`${r.job}/${r.family}`} className="hover:bg-zinc-900/50">
                <td className="px-2 py-1.5">
                  <span className="text-zinc-500">{r.job} · </span>
                  <span className="font-mono text-zinc-200">{r.family}</span>
                </td>
                <td className="px-2 py-1.5 text-zinc-400">{r.kind}</td>
                <td className="px-2 py-1.5 text-right font-mono text-zinc-300 tabular-nums">
                  {formatNumber(r.series)}
                  {r.scored < r.series && <span className="text-zinc-500"> ({formatNumber(r.scored)} scored)</span>}
                </td>
                <td
                  className={`px-2 py-1.5 text-right font-mono tabular-nums ${r.anomalous ? 'text-rose-300' : 'text-zinc-500'}`}
                >
                  {formatNumber(r.anomalous)}
                </td>
                <td
                  className="px-2 py-1.5 text-right font-mono text-zinc-300 tabular-nums"
                  title="the shape and level bits of the newest samples, up to 64 a series"
                >
                  {percent(r.recent_kmeans, r.recent)} <span className="text-zinc-600">/</span>{' '}
                  {percent(r.recent_level, r.recent)}
                </td>
                <td
                  className="px-2 py-1.5 text-right font-mono text-zinc-400 tabular-nums"
                  title="the shape and level bits of every sample since the start"
                >
                  {percent(r.kmeans, r.samples)} <span className="text-zinc-600">/</span> {percent(r.level, r.samples)}
                </td>
                <Lately r={byFamily.get(`${r.job}/${r.family}`)} />
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      <p className="text-xs text-zinc-500">
        Bits are shape / level: the share of samples whose models all found them unusual. About 1% is the models' own
        noise. Candidates are those the family's signals took part in over the last {days} days, with the feedback their
        findings got; noise includes wrong cause. A family with many candidates, mostly noise, is the one to tune.
      </p>
    </div>
  )
}

const bitsText = (shape: boolean, level: boolean) =>
  shape && level ? 'shape and level' : shape ? 'shape' : level ? 'level' : 'calm'

function Anomalous({ rows, more, tz }: { rows: AnomalousRow[]; more: number; tz: string }) {
  if (rows.length === 0) return <p className="text-sm text-zinc-500">No series is anomalous now.</p>
  return (
    <div className="space-y-2">
      <ul className="divide-y divide-zinc-800/80 rounded-lg ring-1 ring-zinc-800">
        {rows.map((r) => (
          <li key={r.key} className="flex flex-wrap items-center gap-x-4 gap-y-1 px-3 py-2">
            <div className="min-w-0 flex-1">
              <Link to={seriesLink(r.key)} className="font-mono text-sm break-all text-zinc-100 hover:text-violet-200">
                {r.query}
              </Link>
              <div className="text-xs text-zinc-500">
                {r.entity} · {r.kind} · <span className="text-zinc-300">{bitsText(r.shape, r.level)}</span> since{' '}
                {formatShort(r.since, tz)}
              </div>
            </div>
            <Spark values={r.values ?? []} lo={r.lo} hi={r.hi} hot />
            <div className="w-40 text-right text-xs text-zinc-400">
              <span className="font-mono text-zinc-200">{formatNumber(r.value)}</span>, usually {formatNumber(r.lo)}–
              {formatNumber(r.hi)}
              <div className={r.level && !r.shape ? 'text-fuchsia-300/90' : 'text-amber-300/90'}>
                {r.ratio >= 1000 ? 'far' : `${r.ratio.toFixed(1)}×`}{' '}
                {r.shape && r.level ? 'beyond its bar and range' : r.level ? 'outside its range' : 'beyond its bar'}
              </div>
            </div>
          </li>
        ))}
      </ul>
      {more > 0 && (
        <p className="text-xs text-zinc-500">and {formatNumber(more)} more, less far beyond their bar or range</p>
      )}
    </div>
  )
}

function Displays({ tz }: { tz: string }) {
  const [display, setDisplay] = useWallDisplay()
  const [pin, setPin] = useState<{ layout: number; pixel: number }>()
  useDisplayStream(display, pin)
  const wall = useWall(display)
  const jury = useJury(display, pin)
  const shown = useShownDisplay(display, wall.isPlaceholderData)
  const layout = wall.data?.layout
  const frame = wall.data?.frame
  if (wall.error) return <ErrorBox error={wall.error} what="the LED wall" />
  if (!frame || !layout || frame.layout !== layout.version) return <Loading what="the LED wall" />
  const marked = jury.data && !wall.isPlaceholderData && jury.data.layout === layout.version ? jury.data : undefined
  return (
    <div className="grid gap-4 xl:grid-cols-[minmax(0,3fr)_minmax(0,2fr)]">
      <div className="rounded-xl bg-slate-950/70 p-3 ring-1 ring-slate-800/70">
        <div className="mb-2">
          <WallControls
            layout={layout}
            display={display}
            onChange={(d) => {
              // A pin is by pixel, which is another series in another display.
              setDisplay(d)
              setPin(undefined)
            }}
          />
        </div>
        <div className={`transition-opacity ${wall.isPlaceholderData ? 'opacity-50' : ''}`}>
          <LedWall
            key={displayKey(shown)}
            display={shown}
            layout={layout}
            frame={frame}
            marked={marked?.pixel}
            markedName={marked && shortName(marked.name)}
            onPick={(pixel) => !wall.isPlaceholderData && setPin({ layout: layout.version, pixel })}
            height={520}
          />
        </div>
      </div>
      <div className="rounded-xl bg-slate-950/70 p-3 ring-1 ring-slate-800/70">
        {jury.data ? (
          <>
            <Jury view={jury.data} tz={tz} onUnpin={() => setPin(undefined)} />
            <Link
              to={seriesLink(jury.data.key)}
              className="mt-2 inline-block text-xs text-violet-300 hover:text-violet-200"
            >
              This series in detail
            </Link>
          </>
        ) : (
          <Loading what="the jury" />
        )}
      </div>
    </div>
  )
}

export default function MetricMLPage() {
  useTitle('Metric ML')
  const tz = useTimezone()
  const [params, setParams] = useSearchParams()
  const tab: Tab = tabs.some((t) => t.key === params.get('tab')) ? (params.get('tab') as Tab) : 'overview'
  const ml = useMetricML()
  const notHere = ml.error instanceof ApiError && ml.error.status === 501 ? ml.error.message : undefined
  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-baseline justify-between gap-2">
        <h1 className="text-lg font-semibold tracking-tight text-zinc-50">
          Metric ML <span className="ml-1 text-sm font-normal text-zinc-500">learned models of every series</span>
        </h1>
        <span className="flex items-center gap-3 text-xs text-zinc-500">
          {ml.data && <>as of {formatClock(ml.data.at, tz)}</>}
          <Link to="/showcase" className="text-violet-300 hover:text-violet-200">
            Full screen displays
          </Link>
        </span>
      </div>
      <nav className="flex gap-1 overflow-x-auto border-b border-zinc-800" aria-label="Metric ML">
        {tabs.map((t) => (
          <button
            key={t.key}
            type="button"
            onClick={() => setParams(t.key === 'overview' ? {} : { tab: t.key })}
            aria-current={tab === t.key ? 'page' : undefined}
            className={`border-b-2 px-3 py-2 text-sm whitespace-nowrap ${
              tab === t.key ? 'border-violet-400 text-zinc-50' : 'border-transparent text-zinc-400 hover:text-zinc-200'
            }`}
          >
            {t.label}
            {t.key === 'anomalous' && ml.data && ml.data.totals.anomalous > 0 && (
              <span className="ml-1.5 rounded-full bg-rose-500/20 px-1.5 text-xs text-rose-300">
                {ml.data.totals.anomalous}
              </span>
            )}
          </button>
        ))}
      </nav>
      {notHere ? (
        <p className="text-zinc-400">{notHere}</p>
      ) : tab === 'displays' ? (
        <Displays tz={tz} />
      ) : ml.error ? (
        <ErrorBox error={ml.error} what="the learned models" />
      ) : !ml.data ? (
        <Loading what="the learned models" />
      ) : tab === 'families' ? (
        <Families rows={ml.data.families} recent={ml.data.recent} days={ml.data.recent_days} />
      ) : tab === 'anomalous' ? (
        <Anomalous rows={ml.data.anomalous} more={ml.data.anomalous_more} tz={tz} />
      ) : (
        <Overview o={ml.data} tz={tz} />
      )}
    </div>
  )
}
