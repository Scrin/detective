import { useState } from 'react'
import { Link, useSearchParams } from 'react-router'
import { ApiError } from '../api/client'
import { useMetricMLSeries } from '../api/queries'
import type { MetricMLSeries } from '../api/types'
import { ErrorBox, Loading, Panel } from '../components/ui'
import { formatClock, formatNumber, formatShort } from '../lib/format'
import { useTimezone, useTitle } from '../lib/hooks'
import { coversDay, decided, levelCount, shapeCount } from '../lib/verdict'
import HowModelsDecide from '../components/HowModelsDecide'
import { shortName } from '../lib/names'

// One modelled series: its values over its training window against its usual range, when it was anomalous, its ring
// of models and its numbers. Its labels come from the metrics store: they're shown as text only.

const tapeColours: Record<string, string> = { c: '#27272a', k: '#f59e0b', l: '#d946ef', b: '#f43f5e' }
const tapeNames: Record<string, string> = { c: 'calm', k: 'shape', l: 'level', b: 'shape and level' }

// The spans it was anomalous in: the stored ones, which have ended, and the one it's in now, to `now`.
function anomalousSpans(s: MetricMLSeries, now: string) {
  return [...s.intervals, ...(s.anomalous && s.since ? [{ from: s.since, to: now }] : [])]
}

function ValuesChart({ s, tz }: { s: MetricMLSeries; tz: string }) {
  const [at, setAt] = useState<number>()
  const values = s.values ?? []
  if (values.length < 2) return <p className="text-xs text-zinc-500">No values yet.</p>
  const w = 900
  const h = 180
  const total = h + 14
  const t0 = Date.parse(values[0]!.t)
  const t1 = Date.parse(values[values.length - 1]!.t)
  const span = Math.max(t1 - t0, 1)
  const xs = values.map((p) => p.x)
  const lo = Math.min(...xs, s.band[0])
  const hi = Math.max(...xs, s.band[1])
  const range = hi - lo || 1
  const x = (t: number) => ((t - t0) / span) * w
  const y = (v: number) => h - 6 - ((v - lo) / range) * (h - 12)
  const line = values.map((p, i) => `${i ? 'L' : 'M'} ${x(Date.parse(p.t)).toFixed(1)} ${y(p.x).toFixed(1)}`).join(' ')
  const spans = anomalousSpans(s, values[values.length - 1]!.t)
    .map((iv) => [Math.max(Date.parse(iv.from), t0), Math.min(Date.parse(iv.to), t1)] as const)
    .filter(([a, b]) => b > a)
  // The tape's bits are the newest scored samples': they line up with the newest values.
  const tape = [...s.tape]
  const cell = w / Math.max(values.length, 1)
  const tapeAt = (i: number) => tape[i - (values.length - tape.length)]
  // The scale's ends always, the usual range's edges where they don't crowd them.
  const ticks: { v: number; band: boolean }[] = []
  for (const t of [
    { v: hi, band: false },
    { v: lo, band: false },
    { v: s.band[1], band: true },
    { v: s.band[0], band: true },
  ]) {
    if (ticks.every((k) => Math.abs(y(k.v) - y(t.v)) >= 16)) ticks.push(t)
  }
  const shown = at !== undefined ? values[at]! : values[values.length - 1]!
  const shownBit = tapeAt(at ?? values.length - 1)
  const bandTop = y(s.band[1])
  const bandHeight = Math.max(2, y(s.band[0]) - bandTop)
  return (
    <figure>
      <div className="mb-1 text-right font-mono text-xs text-zinc-300 tabular-nums">
        {formatNumber(shown.x)}
        <span className="ml-1.5 text-zinc-500">
          {at !== undefined ? `at ${formatClock(shown.t, tz)}` : 'now'}
          {shownBit && ` · ${tapeNames[shownBit] ?? shownBit}`}
        </span>
      </div>
      <div className="relative pl-14">
        {ticks.map((k) => (
          <span
            key={`${k.band}${k.v}`}
            className={`absolute left-0 w-12 -translate-y-1/2 text-right font-mono text-[10px] ${k.band ? 'text-teal-400/80' : 'text-zinc-500'}`}
            style={{ top: `${((100 * y(k.v)) / total).toFixed(2)}%` }}
          >
            {formatNumber(k.v)}
          </span>
        ))}
        <svg
          viewBox={`0 0 ${w} ${total}`}
          className="block w-full"
          role="img"
          aria-label="its values against the usual range"
          onMouseMove={(e) => {
            const r = e.currentTarget.getBoundingClientRect()
            const t = t0 + ((e.clientX - r.left) / r.width) * span
            let best = 0
            for (let i = 1; i < values.length; i++)
              if (Math.abs(Date.parse(values[i]!.t) - t) < Math.abs(Date.parse(values[best]!.t) - t)) best = i
            setAt(best)
          }}
          onMouseLeave={() => setAt(undefined)}
        >
          {spans.map(([a, b], i) => (
            <rect key={i} x={x(a)} y={0} width={Math.max(1, x(b) - x(a))} height={h} fill="#f43f5e" opacity={0.12} />
          ))}
          <rect x={0} y={bandTop} width={w} height={bandHeight} fill="#14b8a6" opacity={0.18} />
          {[bandTop, bandTop + bandHeight].map((by) => (
            <line
              key={by}
              x1={0}
              x2={w}
              y1={by}
              y2={by}
              stroke="#2dd4bf"
              strokeOpacity={0.55}
              strokeDasharray="4 4"
              vectorEffect="non-scaling-stroke"
            />
          ))}
          <path
            d={line}
            fill="none"
            stroke={s.anomalous ? '#fbbf24' : '#93c5fd'}
            strokeWidth={1.5}
            vectorEffect="non-scaling-stroke"
          />
          {tape.map((c, i) => (
            <rect
              key={i}
              x={(values.length - tape.length + i) * cell}
              y={h + 4}
              width={Math.max(1, cell - 0.5)}
              height={8}
              fill={tapeColours[c] ?? '#27272a'}
            />
          ))}
          {at !== undefined && (
            <>
              <line
                x1={x(Date.parse(shown.t))}
                x2={x(Date.parse(shown.t))}
                y1={0}
                y2={total}
                stroke="#71717a"
                strokeDasharray="2 3"
                vectorEffect="non-scaling-stroke"
              />
              <circle
                cx={x(Date.parse(shown.t))}
                cy={y(shown.x)}
                r={4}
                fill={s.anomalous ? '#fbbf24' : '#93c5fd'}
                stroke="#18181b"
                strokeWidth={2}
              />
            </>
          )}
        </svg>
      </div>
      <figcaption className="mt-1 flex justify-between gap-4 pl-14 text-[11px] text-zinc-500">
        <span>{formatShort(values[0]!.t, tz)}</span>
        <span className="text-center">
          usual range shaded green, anomalous spans red; under it, the newest samples' bits:{' '}
          <span className="text-amber-400">shape</span>, <span className="text-fuchsia-400">level</span>,{' '}
          <span className="text-rose-400">both</span>
        </span>
        <span>{formatClock(values[values.length - 1]!.t, tz)}</span>
      </figcaption>
    </figure>
  )
}

function Ring({ s, tz }: { s: MetricMLSeries; tz: string }) {
  const models = s.models ?? []
  if (models.length === 0) return <p className="text-xs text-zinc-500">No models yet: it's warming up.</p>
  const now = s.values?.length ? s.values[s.values.length - 1]!.t : models[models.length - 1]!.to
  const spans = anomalousSpans(s, now)
  const t0 = Math.min(...models.map((m) => Date.parse(m.from)), ...spans.map((iv) => Date.parse(iv.from)))
  const t1 = Math.max(Date.parse(models[models.length - 1]!.to), Date.parse(now))
  const span = Math.max(t1 - t0, 1)
  const pct = (t: number) => `${((100 * (t - t0)) / span).toFixed(2)}%`
  // One grid, so the ranges get a column of their own as wide as the widest, and no bar runs under one.
  return (
    <div className="grid grid-cols-[1fr_auto] items-center gap-x-3 gap-y-0.5">
      <div className="relative mb-1 h-3 rounded bg-zinc-900" aria-label="when it was anomalous">
        {spans.map((iv, i) => (
          <div
            key={i}
            className="absolute inset-y-0 rounded-sm bg-rose-500/60"
            style={{
              left: pct(Math.max(Date.parse(iv.from), t0)),
              width: `max(2px, ${((100 * (Date.parse(iv.to) - Math.max(Date.parse(iv.from), t0))) / span).toFixed(2)}%)`,
            }}
            title={`anomalous ${formatShort(iv.from, tz)}–${formatClock(iv.to, tz)}`}
          />
        ))}
      </div>
      <span className="mb-1 text-[10px] text-zinc-500">anomalous</span>
      {models.map((m, i) => (
        <div
          key={i}
          className="contents"
          title={`trained on ${formatShort(m.from, tz)}–${formatClock(m.to, tz)}; range ${formatNumber(m.lo)}–${formatNumber(m.hi)}`}
        >
          <div className="relative h-3">
            <div
              className={`absolute inset-y-0 rounded-sm ${m.flat ? 'bg-zinc-600' : 'bg-indigo-500/60'}`}
              style={{ left: pct(Date.parse(m.from)), width: pct(t0 + Date.parse(m.to) - Date.parse(m.from)) }}
            />
          </div>
          <span className="text-right font-mono text-[10px] text-zinc-400">
            {formatNumber(m.lo)}–{formatNumber(m.hi)}
            {m.flat && ' · flat'}
          </span>
        </div>
      ))}
      <div className="mt-1 flex justify-between gap-4 text-[11px] text-zinc-500">
        <span>{formatShort(new Date(t0).toISOString(), tz)}</span>
        <span className="text-center">
          {models.length} models, oldest first, each over the window it learned from
          {s.next_train && <>; the next at {formatClock(s.next_train, tz)}</>}
        </span>
        <span>{formatShort(new Date(t1).toISOString(), tz)}</span>
      </div>
    </div>
  )
}

export default function MetricMLSeriesPage() {
  const [params] = useSearchParams()
  const key = params.get('key') ?? ''
  const tz = useTimezone()
  const q = useMetricMLSeries(key)
  const s = q.data
  const short = shortName(s?.name)
  useTitle(s ? (short ? `${s.family} · ${short}` : s.family) : 'Series')
  if (!key) return <p className="text-zinc-400">No series asked for.</p>
  if (q.error instanceof ApiError && (q.error.status === 404 || q.error.status === 501)) {
    return <p className="text-zinc-400">{q.error.message}</p>
  }
  if (q.error) return <ErrorBox error={q.error} what="the series" />
  if (!s) return <Loading what="the series" />
  const bits = decided(s.verdict)
  const levelOn = coversDay(s.models ?? [])
  const stats = s.stats
  return (
    <div className="space-y-4">
      <div>
        <Link to="/metricml" className="text-xs text-violet-300 hover:text-violet-200">
          Metric ML
        </Link>
        <h1 className="mt-1 font-mono text-lg break-all text-zinc-50">{s.query}</h1>
        <div className="mt-1 flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-zinc-400">
          <span>{s.entity}</span>
          <span>{s.kind}</span>
          {s.retyped && !s.reverted && (
            <span className="text-zinc-500">a gauge that only rose, modelled as a counter's rate</span>
          )}
          {s.reverted && <span className="text-zinc-500">a gauge again, after it fell like one</span>}
          {s.constant && <span className="text-zinc-500">constant lately</span>}
          {s.anomalous ? (
            <span className="rounded border border-rose-500 px-1.5 font-semibold text-rose-300 uppercase">
              anomalous{s.since && ` since ${formatShort(s.since, tz)}`}
            </span>
          ) : (
            <span className="text-emerald-300/80">not anomalous</span>
          )}
          <span>
            newest sample unusual by: <span className="text-zinc-200">{bits === 'calm' ? 'neither check' : bits}</span>;
            shape {shapeCount(s.verdict)}; level {levelCount(s.verdict, s.models?.length ?? 0, levelOn)}
          </span>
        </div>
      </div>
      <Panel title="Its values over its training window">
        <ValuesChart s={s} tz={tz} />
      </Panel>
      <Panel title="Its models">
        <Ring s={s} tz={tz} />
        <details className="mt-3 border-t border-zinc-800 pt-2">
          <summary className="cursor-pointer text-xs text-violet-300/90 hover:text-violet-200">
            How the models decide
          </summary>
          <div className="mt-2">
            <HowModelsDecide />
          </div>
        </details>
      </Panel>
      <div className="grid gap-4 md:grid-cols-2">
        <Panel title="Its numbers since the start">
          <dl className="grid grid-cols-2 gap-x-4 gap-y-1 text-sm">
            <dt className="text-zinc-500">samples scored</dt>
            <dd className="font-mono text-zinc-200">{formatNumber(stats.scored)}</dd>
            <dt className="text-zinc-500">shape bits</dt>
            <dd className="font-mono text-zinc-200">{formatNumber(stats.kmeans)}</dd>
            <dt className="text-zinc-500">level bits</dt>
            <dd className="font-mono text-zinc-200">{formatNumber(stats.level)}</dd>
            <dt className="text-zinc-500">samples anomalous</dt>
            <dd className="font-mono text-zinc-200">{formatNumber(stats.anomalous)}</dd>
            <dt className="text-zinc-500">trainings that kept the old models</dt>
            <dd className="font-mono text-zinc-200">{formatNumber(s.kept_old)}</dd>
            <dt className="text-zinc-500">new normals learned</dt>
            <dd className="font-mono text-zinc-200">{formatNumber(s.absorbed)}</dd>
            <dt className="text-zinc-500">first seen</dt>
            <dd className="font-mono text-zinc-200">{formatShort(s.first, tz)}</dd>
            <dt className="text-zinc-500">scraped every</dt>
            <dd className="font-mono text-zinc-200">{s.step_seconds ? `${s.step_seconds} s` : '–'}</dd>
          </dl>
        </Panel>
        <Panel title="Its labels">
          <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1 font-mono text-xs">
            {Object.entries(s.labels)
              .sort(([a], [b]) => a.localeCompare(b))
              .map(([k, v]) => (
                <div key={k} className="contents">
                  <dt className="text-zinc-500">{k}</dt>
                  <dd className="break-all text-zinc-300">{v}</dd>
                </div>
              ))}
          </dl>
        </Panel>
      </div>
    </div>
  )
}
