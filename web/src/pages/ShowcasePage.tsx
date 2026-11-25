import { useEffect, useState, type ReactNode } from 'react'
import { Link } from 'react-router'
import { ApiError } from '../api/client'
import { useFindings, useJury, useWall } from '../api/queries'
import { useDisplayStream } from '../api/stream'
import type { WallFrame } from '../api/types'
import Jury from '../components/Jury'
import LedWall from '../components/LedWall'
import { ErrorBox, Loading } from '../components/ui'
import { formatClock } from '../lib/format'
import { useTimezone, useTitle } from '../lib/hooks'

// The learned models' live displays, full screen for a TV or a spare tab: the LED wall of every modelled series,
// the jury on one of them, and the findings of the last day that a metricml signal took part in.

function Stage({
  title,
  note,
  side,
  grow,
  children,
}: {
  title: string
  note?: string
  side?: ReactNode
  /** Whether it takes the rest of its column's height. */
  grow?: boolean
  children: ReactNode
}) {
  return (
    <section
      aria-label={title}
      className={`rounded-xl bg-slate-950/70 p-3 shadow-2xl ring-1 shadow-black/40 ring-slate-800/70 backdrop-blur ${grow ? 'flex-1' : ''}`}
    >
      <div className="mb-2 flex flex-wrap items-baseline justify-between gap-x-4 gap-y-1">
        <h2 className="flex items-baseline gap-2">
          <span className="text-base font-semibold tracking-tight text-slate-100">{title}</span>
          {note && <span className="text-xs text-slate-500">{note}</span>}
        </h2>
        {side}
      </div>
      {children}
    </section>
  )
}

const legend: [string, string][] = [
  ['shape', 'bg-amber-400 shadow-[0_0_8px_2px_rgba(251,191,36,0.7)]'],
  ['level', 'bg-fuchsia-400 shadow-[0_0_8px_2px_rgba(232,121,249,0.7)]'],
  ['both', 'bg-rose-500 shadow-[0_0_8px_2px_rgba(244,63,94,0.7)]'],
  ['constant', 'bg-blue-900'],
  ['warming up', 'bg-slate-700'],
]

function Legend() {
  return (
    <span className="flex flex-wrap items-center gap-x-3 gap-y-1 text-[11px] text-slate-400">
      {legend.map(([label, swatch]) => (
        <span key={label} className="flex items-center gap-1.5">
          <span className={`size-2 rounded-[2px] ${swatch}`} aria-hidden />
          {label}
        </span>
      ))}
    </span>
  )
}

function Ticker({ frame }: { frame: WallFrame }) {
  const t = frame.ticker
  const item = (value: number, label: string, tone = 'text-slate-50', glow = '') => (
    <span className="flex items-baseline gap-2">
      <span className={`font-mono text-3xl font-semibold tracking-tight tabular-nums ${tone} ${glow}`}>
        {value.toLocaleString('en')}
      </span>
      <span className="text-sm text-slate-400">{label}</span>
    </span>
  )
  return (
    <div className="mt-3 flex flex-wrap items-baseline gap-x-10 gap-y-2 border-t border-slate-800/80 px-1 pt-3">
      {item(t.series, 'series')}
      {item(t.models, 'models')}
      {item(
        t.lit,
        'lit now',
        t.lit > 0 ? 'text-amber-300' : 'text-slate-50',
        t.lit > 0 ? 'drop-shadow-[0_0_10px_rgba(251,191,36,0.7)]' : '',
      )}
      {item(
        t.anomalous,
        'anomalous',
        t.anomalous > 0 ? 'text-rose-400' : 'text-slate-50',
        t.anomalous > 0 ? 'drop-shadow-[0_0_10px_rgba(244,63,94,0.7)]' : '',
      )}
      {frame.signals.length > 0 &&
        item(frame.signals.length, frame.signals.length === 1 ? 'signal open' : 'signals open', 'text-violet-300')}
    </div>
  )
}

function AnomaliesNow({ tz }: { tz: string }) {
  const findings = useFindings('24h')
  const ml = (findings.data ?? []).filter((f) => f.detectors?.includes('metricml')).slice(0, 6)
  return (
    <Stage title="Anomalies now" note="the last day's findings with a metricml signal" grow>
      {ml.length === 0 ? (
        <p className="text-xs text-slate-500">No findings with a metricml signal in the last 24 hours.</p>
      ) : (
        <ul className="divide-y divide-slate-800/80">
          {ml.map((f) => (
            <li key={f.id} className="flex items-baseline gap-3 py-1.5 text-sm">
              <span className="font-mono text-xs text-slate-500">{formatClock(f.start, tz)}</span>
              <Link
                to={`/findings/${f.short_id}`}
                className="min-w-0 flex-1 truncate text-slate-200 hover:text-violet-200"
              >
                {f.verdict.title}
              </Link>
              <span className="text-xs text-slate-500">{f.verdict.verdict}</span>
            </li>
          ))}
        </ul>
      )}
    </Stage>
  )
}

/** The wall's height: the window's, less the header, the panel's title and the ticker, at least 420 pixels. */
function useWallHeight() {
  const get = () => Math.max(420, (typeof window === 'undefined' ? 900 : window.innerHeight) - 230)
  const [h, setH] = useState(get)
  useEffect(() => {
    const on = () => setH(get())
    window.addEventListener('resize', on)
    return () => window.removeEventListener('resize', on)
  }, [])
  return h
}

export default function ShowcasePage() {
  useTitle('Showcase')
  const tz = useTimezone()
  const [pin, setPin] = useState<{ layout: number; pixel: number }>()
  useDisplayStream(pin)
  const wall = useWall()
  const jury = useJury(pin)
  const layout = wall.data?.layout
  const frame = wall.data?.frame
  const wallHeight = useWallHeight()
  const notHere = wall.error instanceof ApiError && wall.error.status === 501 ? wall.error.message : undefined
  return (
    <div className="min-h-screen bg-[radial-gradient(ellipse_at_top,#14203d_0%,#070b16_55%,#04060c_100%)] px-4 py-4 text-slate-300 sm:px-6">
      <header className="mb-4 flex flex-wrap items-center gap-x-6 gap-y-2">
        <Link to="/" className="text-xl font-semibold tracking-tight">
          <span className="bg-gradient-to-r from-indigo-300 via-violet-300 to-fuchsia-300 bg-clip-text text-transparent">
            Detective
          </span>
          <span className="ml-2 font-normal text-slate-400">learned models, live</span>
        </Link>
        {frame && (
          <span className="flex items-center gap-2 rounded-full bg-slate-900/70 px-3 py-1 text-xs text-slate-300 ring-1 ring-slate-700/60">
            <span className="relative flex size-2">
              <span className="absolute inline-flex size-full animate-ping rounded-full bg-emerald-400 opacity-60" />
              <span className="relative inline-flex size-2 rounded-full bg-emerald-400" />
            </span>
            live, as of {formatClock(frame.at, tz)}
          </span>
        )}
      </header>
      {notHere ? (
        <p className="mt-10 max-w-xl text-slate-400">{notHere}</p>
      ) : wall.error ? (
        <ErrorBox error={wall.error} what="the LED wall" />
      ) : !frame || !layout || frame.layout !== layout.version ? (
        <Loading what="the LED wall" />
      ) : (
        <div className="grid gap-4 xl:grid-cols-[minmax(0,3fr)_minmax(0,2fr)]">
          <Stage title="LED wall" note="every metric series is one light, grouped by job" side={<Legend />}>
            <LedWall
              layout={layout}
              frame={frame}
              marked={jury.data && jury.data.layout === layout.version ? jury.data.pixel : undefined}
              onPick={(pixel) => setPin({ layout: layout.version, pixel })}
              height={wallHeight}
            />
            <Ticker frame={frame} />
          </Stage>
          <div className="flex flex-col gap-4">
            <div className="rounded-xl bg-slate-950/70 p-3 shadow-2xl ring-1 shadow-black/40 ring-slate-800/70 backdrop-blur">
              {jury.data ? (
                <Jury view={jury.data} tz={tz} onUnpin={() => setPin(undefined)} />
              ) : jury.error ? (
                <p className="text-xs text-slate-500">{jury.error.message}</p>
              ) : (
                <Loading what="the jury" />
              )}
            </div>
            <AnomaliesNow tz={tz} />
          </div>
        </div>
      )}
    </div>
  )
}
