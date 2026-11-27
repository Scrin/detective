import { useEffect, useMemo, useState, type ReactNode } from 'react'
import { Link } from 'react-router'
import { ApiError } from '../api/client'
import { useFindings, useJury, useWall } from '../api/queries'
import { displayKey, useDisplayStream } from '../api/stream'
import type { JuryPin, WallDisplay, WallFrame, WallLayout, WallSignal } from '../api/types'
import Jury from '../components/Jury'
import LedWall from '../components/LedWall'
import WallControls from '../components/WallControls'
import { ErrorBox, Loading } from '../components/ui'
import { logPick, pickedFor, type Pick } from '../lib/caselog'
import { shortName } from '../lib/names'
import { formatClock } from '../lib/format'
import { useShownDisplay, useTimezone, useTitle, useWallDisplay } from '../lib/hooks'
import { useCountUp } from '../lib/motion'
import { decodePixels, newSignals, pinWithKey, scoreRates, signalNews, wallGroups, type ScoredAt } from '../lib/wall'

// The learned models' live displays, full screen for a TV or a spare tab: the LED wall of every modelled series,
// grouped as the viewer chooses, with a banner when a signal opens; the jury on one of them; the autopilot's recent
// picks; and the findings of the last day that a metricml signal took part in. The ticker's numbers count to their new values, and gives the
// samples scored a minute, measured in the browser from the running count, with the last ten minutes' as a line.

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

/** A number counting to its new value. */
function Count({ value, className }: { value: number; className: string }) {
  return <span className={className}>{useCountUp(value).toLocaleString('en')}</span>
}

/** A sparkline of rates, oldest first, from 0 up to the highest. */
function Spark({ values }: { values: number[] }) {
  if (values.length < 2) return null
  const w = 96
  const h = 24
  const top = Math.max(...values) || 1
  const pts = values.map((v, i) => [(i / (values.length - 1)) * w, h - 1 - (v / top) * (h - 2)] as const)
  const line = pts.map(([x, y], i) => `${i ? 'L' : 'M'} ${x.toFixed(1)} ${y.toFixed(1)}`).join(' ')
  const [lx, ly] = pts[pts.length - 1]!
  return (
    <svg viewBox={`0 0 ${w} ${h}`} width={w} height={h} className="self-center overflow-visible" aria-hidden>
      <path d={`${line} L ${w} ${h} L 0 ${h} Z`} fill="#2dd4bf" opacity={0.12} />
      <path d={line} fill="none" stroke="#5eead4" strokeWidth={1.5} strokeLinejoin="round" />
      <circle cx={lx} cy={ly} r={2.5} fill="#ccfbf1" />
    </svg>
  )
}

/** The samples scored a minute, from the running count in the frames of a display as they come: a sample a second
 * kept, eleven minutes of them, for the rate and ten minutes of sparkline. The count is of the series the display
 * shows, so another display starts again. */
function useScoreRates(frame: WallFrame | undefined, display: string) {
  const [state, setState] = useState<{ display: string; samples: ScoredAt[] }>({ display, samples: [] })
  const samples = state.display === display ? state.samples : []
  const t = frame ? Date.parse(frame.at) : NaN
  const last = samples[samples.length - 1]
  if (frame && Number.isFinite(t) && (t !== last?.t || state.display !== display)) {
    // A frame from before the last one, as after a restart, starts the count again.
    let keep = last && t > last.t ? samples.filter((x) => x.t >= t - 11 * 60_000) : []
    const before = keep[keep.length - 2]
    if (before && t - before.t < 1000) keep = keep.slice(0, -1)
    setState({ display, samples: [...keep, { t, scored: frame.ticker.scored }] })
  }
  return useMemo(() => scoreRates(state.samples, state.samples[state.samples.length - 1]?.t ?? 0), [state])
}

function Ticker({ frame, rate, spark }: { frame: WallFrame; rate?: number; spark: number[] }) {
  const t = frame.ticker
  const item = (value: number, label: string, tone = 'text-slate-50', glow = '') => (
    <span className="flex items-baseline gap-2">
      <Count value={value} className={`font-mono text-3xl font-semibold tracking-tight tabular-nums ${tone} ${glow}`} />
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
      <span className="flex items-baseline gap-2" title="Samples scored a minute; the line is the last ten minutes'">
        {rate === undefined ? (
          <span className="font-mono text-3xl font-semibold text-slate-600">…</span>
        ) : (
          <Count
            value={Math.round(rate)}
            className="font-mono text-3xl font-semibold tracking-tight text-teal-200 tabular-nums"
          />
        )}
        <span className="text-sm text-slate-400">samples a minute</span>
        <Spark values={spark} />
      </span>
    </div>
  )
}

/** A banner for a signal that just opened, for a few seconds. */
interface Banner {
  n: number
  title: string
  detail: string
  open: boolean
}

/** The banner for the newest signal to open, gone after 6 seconds; none for the signals open when the page opened, or
 * when another display was chosen. */
function useSignalBanner(layout: WallLayout | undefined, frame: WallFrame | undefined, display: string) {
  const groups = useMemo(() => (layout ? wallGroups(layout) : undefined), [layout])
  const [seen, setSeen] = useState<{ display: string; signals: WallSignal[] }>()
  const [banner, setBanner] = useState<Banner>()
  if (frame && (frame.signals !== seen?.signals || display !== seen.display)) {
    setSeen({ display, signals: frame.signals })
    const fresh = seen?.display === display ? newSignals(seen.signals, frame.signals) : []
    const news = groups && layout?.version === frame.layout && signalNews(fresh, groups, decodePixels(frame.pixels))
    if (news) setBanner({ n: (banner?.n ?? 0) + 1, ...news })
  }
  useEffect(() => {
    if (!banner) return
    const t = setTimeout(() => setBanner(undefined), 6000)
    return () => clearTimeout(t)
  }, [banner])
  return banner
}

function SignalBanner({ banner }: { banner: Banner }) {
  return (
    <div
      key={banner.n}
      role="status"
      className="motion-banner pointer-events-none absolute inset-x-0 top-4 z-10 flex justify-center px-4"
    >
      <div
        className={`max-w-full rounded-lg bg-slate-950/85 px-4 py-2 text-center shadow-2xl ring-1 backdrop-blur ${banner.open ? 'shadow-rose-900/40 ring-rose-400/60' : 'shadow-violet-900/40 ring-violet-400/50'}`}
      >
        <div
          className={`text-[11px] font-medium tracking-wider uppercase ${banner.open ? 'text-rose-300' : 'text-violet-300'}`}
        >
          {banner.open ? 'Signal opened a candidate' : 'Signal opened'}
        </div>
        <div className="truncate font-mono text-base text-slate-50">{banner.title}</div>
        <div className="text-xs text-slate-300">{banner.detail}</div>
      </div>
    </div>
  )
}

const foundTone: Record<Pick['found'], string> = {
  'shape and level': 'text-rose-400',
  shape: 'text-amber-300',
  level: 'text-fuchsia-300',
  calm: 'text-slate-500',
}

function CaseLog({
  cases,
  current,
  tz,
  onPick,
}: {
  cases: Pick[]
  current?: string
  tz: string
  onPick: (p: Pick) => void
}) {
  return (
    <Stage title="Case log" note="the autopilot's picks; pick one to pin it">
      {cases.length === 0 ? (
        <p className="text-xs text-slate-500">The series the autopilot puts before the jury show here.</p>
      ) : (
        <ol className="space-y-0.5">
          {cases.map((c) => (
            <li key={`${c.key}@${c.at}`} className="motion-fade">
              <button
                type="button"
                onClick={() => onPick(c)}
                title="Pin this series"
                className={`flex w-full items-baseline gap-3 rounded px-1.5 py-1 text-left text-xs hover:bg-slate-800/60 ${c.key === current ? 'bg-slate-800/50 ring-1 ring-violet-400/30' : ''}`}
              >
                <span className="font-mono text-slate-500">{formatClock(c.at, tz)}</span>
                <span className="min-w-0 flex-1 truncate">
                  <span className="font-mono text-slate-200">{c.family}</span>
                  {c.name && <span className="text-slate-300"> · {c.name}</span>}
                  <span className="text-slate-500"> on {c.entity}</span>
                </span>
                <span className={foundTone[c.found]}>{c.found}</span>
                <span className="w-16 text-right text-slate-500">{pickedFor[c.why]}</span>
              </button>
            </li>
          ))}
        </ol>
      )}
    </Stage>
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
  const [display, setDisplay] = useWallDisplay()
  const [pin, setPin] = useState<JuryPin>()
  useDisplayStream(display, pin)
  const wall = useWall(display)
  const jury = useJury(display, pin)
  // Once the jury answers a pin by its pixel, the pin follows the series by its key, so a new layout doesn't drop it.
  const keyed = pinWithKey(pin, jury.data, jury.isPlaceholderData)
  if (keyed) setPin(keyed)
  // Another display keeps a pin by key, which finds its series wherever it is, and drops one by pixel.
  const changeDisplay = (d: WallDisplay) => {
    setDisplay(d)
    setPin((p) => (p?.key ? p : undefined))
  }
  const shown = useShownDisplay(display, wall.isPlaceholderData)
  const shownKey = displayKey(shown)
  const layout = wall.data?.layout
  const frame = wall.data?.frame
  // The frame of the display chosen: none while the one before shows.
  const current = wall.isPlaceholderData ? undefined : frame
  const wallHeight = useWallHeight()
  const { rate, spark } = useScoreRates(current, shownKey)
  const banner = useSignalBanner(layout, current, shownKey)
  const marked = jury.data && !wall.isPlaceholderData && jury.data.layout === layout?.version ? jury.data : undefined
  const [cases, setCases] = useState<Pick[]>([])
  if (jury.data) {
    const next = logPick(cases, jury.data)
    if (next !== cases) setCases(next)
  }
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
          <Stage
            title="LED wall"
            note={`every metric series is one light, ${layout.group_by ? `grouped by ${layout.group_by}` : 'not grouped'}`}
            side={
              <div className="flex flex-wrap items-center gap-x-5 gap-y-2">
                <WallControls layout={layout} display={display} onChange={changeDisplay} />
                <Legend />
              </div>
            }
          >
            <div className={`relative transition-opacity ${wall.isPlaceholderData ? 'opacity-50' : ''}`}>
              <LedWall
                key={shownKey}
                display={shown}
                layout={layout}
                frame={frame}
                marked={marked?.pixel}
                markedName={marked && shortName(marked.name)}
                onPick={(pixel) => !wall.isPlaceholderData && setPin({ layout: layout.version, pixel })}
                height={wallHeight}
              />
              {banner && <SignalBanner banner={banner} />}
            </div>
            <Ticker frame={frame} rate={rate} spark={spark} />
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
            <CaseLog
              cases={cases}
              current={jury.data?.key}
              tz={tz}
              onPick={(c) => setPin({ layout: c.layout, pixel: c.pixel, key: c.key })}
            />
            <AnomaliesNow tz={tz} />
          </div>
        </div>
      )}
    </div>
  )
}
