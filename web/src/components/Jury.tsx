import { useId, useState } from 'react'
import { Link } from 'react-router'
import type { JuryModel, JuryView } from '../api/types'
import { formatClock, formatCompact, formatNumber } from '../lib/format'
import { useTween } from '../lib/motion'
import { seriesLink } from '../lib/series'
import { decided, levelCount, shapeCount } from '../lib/verdict'
import HowModelsDecide from './HowModelsDecide'

// The jury: one series' models at work on its newest sample, as a fan of bars, oldest on the left. Each bar's
// length is a model's distance against its bar, which the dashed ring marks; past it, the bar burns amber to red.
// A lamp on the rim lights when the value is outside that model's range. The k-means bit sets when every model that
// votes is past its bar, the level bit when the value is outside every range: the hub gives both checks' counts, the
// one that decided first, so a level anomaly with no bar passed doesn't read as a contradiction.
//
// It moves, briefly: on a new series, the bars open from the hub one after another, the lamps light after them along
// the rim, and the words fade in; on a new sample, the bars and lamps ease to their new values. The chart draws the
// new series' line in from the left, its ranges fading in; on a new sample of the same series, the line slides along
// and the axis eases to fit. The tape moves on by a column. Nothing moves with reduced motion.

/** A bar's full length is this many times its bar. */
const gaugeMax = 3
const cx = 300
const cy = 292
const hub = 66
const rim = 250
const barAt = hub + 4 + (rim - hub - 4) / gaugeMax
/** The hub's word: its largest size, and the width it may take, inside the hub with room to spare. */
const wordMax = 22
const wordRoom = 104

/** The size the hub's word fits its room at, at about half an em a letter: the largest for a short word such as
 * "anomaly", smaller for "unusual shape". */
export function wordSize(word: string): number {
  return Math.min(wordMax, Math.floor(wordRoom / (0.52 * Math.max(1, word.length))))
}
/** How long a bar takes to its length, and how much later each one starts than the one before it, in milliseconds. */
const barMs = 520
const barStagger = 28

const tapeColours: Record<string, string> = { c: '#1e293b', k: '#f59e0b', l: '#d946ef', b: '#f43f5e' }
const tapeLegend: [string, string][] = [
  ['c', 'calm'],
  ['k', 'shape'],
  ['l', 'level'],
  ['b', 'both'],
]

function polar(r: number, deg: number): [number, number] {
  const a = (deg * Math.PI) / 180
  return [cx + r * Math.cos(a), cy - r * Math.sin(a)]
}

/** A wedge from radius r0 to r1 between angles a0 and a1, in degrees from the right, counter-clockwise. */
function wedge(r0: number, r1: number, a0: number, a1: number): string {
  const [x0, y0] = polar(r1, a0)
  const [x1, y1] = polar(r1, a1)
  const [x2, y2] = polar(r0, a1)
  const [x3, y3] = polar(r0, a0)
  return `M ${x0} ${y0} A ${r1} ${r1} 0 0 1 ${x1} ${y1} L ${x2} ${y2} A ${r0} ${r0} 0 0 0 ${x3} ${y3} Z`
}

function hoursAgo(at: string, to: string): string {
  const h = Math.max(0, (Date.parse(at) - Date.parse(to)) / 3_600_000)
  return h < 1 ? `${Math.round(h * 60)} min` : `${Math.round(h)} h`
}

function Fan({ view }: { view: JuryView }) {
  const seats = Math.max(view.seats, view.models.length)
  const step = 180 / seats
  const v = view.verdict
  const abstains = view.models.filter((m) => m.abstains).length
  const word =
    view.anomalous || (v.kmeans && v.level) ? 'anomaly' : v.kmeans ? 'unusual shape' : v.level ? 'out of range' : 'calm'
  const wordColour = word === 'calm' ? '#94a3b8' : word === 'out of range' ? '#e879f9' : '#fb7185'
  // Both checks, the one that decided first; lit when it found the sample unusual.
  const shapeLine = {
    text: v.voters === 0 ? 'shape: no votes yet' : `shape: ${v.agree}/${v.voters} past bar`,
    on: v.kmeans,
  }
  const levelLine = {
    text: view.level_on ? `level: ${v.level_agree}/${view.models.length} out of range` : 'level: after a day',
    on: v.level,
  }
  const lines = v.level && !v.kmeans ? [levelLine, shapeLine] : [shapeLine, levelLine]
  const agreement = lines.map((l) => l.text).join(', ')
  // The bars' lengths and the lamps' light, moving: a new series starts them from nothing, one after another.
  const ratios = useTween(
    view.models.map((m) => (m.abstains ? 0.12 : Math.min(m.ratio, gaugeMax))),
    { restart: view.key, ms: barMs, delay: (i) => i * barStagger },
  )
  const lamps = useTween(
    view.models.map((m) => (view.level_on && m.level >= 1 ? 1 : 0)),
    { restart: view.key, ms: 260, delay: (i) => 240 + i * 36 },
  )
  const bar = (m: JuryModel | undefined, i: number) => {
    // Seat i of seats, oldest on the left: angles from 180° down to 0°.
    const a0 = 180 - i * step - 0.8
    const a1 = 180 - (i + 1) * step + 0.8
    const mid = (a0 + a1) / 2
    const track = <path d={wedge(hub + 4, rim, a0, a1)} fill="#0f172a" opacity={m ? 0.9 : 0.45} />
    if (!m) {
      return (
        <g key={i}>
          {track}
          <path d={wedge(hub + 4, rim, a0, a1)} fill="none" stroke="#1e293b" strokeDasharray="3 4" />
        </g>
      )
    }
    const r1 = hub + 4 + (rim - hub - 4) * (Math.max(0, ratios[i] ?? 0) / gaugeMax)
    const over = !m.abstains && m.ratio >= 1
    const [lx, ly] = polar(rim + 11, mid)
    const light = lamps[i] ?? 0
    return (
      <g key={i}>
        <title>
          {m.abstains
            ? 'Abstains: its window was flat, so it has no scale to judge by'
            : `${m.ratio >= gaugeMax ? `${gaugeMax}× or more` : `${m.ratio.toFixed(2)}×`} its bar; the value is ${
                m.level >= 1 ? `${m.level.toFixed(1)}× its tolerance outside` : 'inside'
              } its range ${formatNumber(m.lo)}–${formatNumber(m.hi)}; trained on ${hoursAgo(view.at, m.from)} to ${hoursAgo(view.at, m.to)} ago`}
        </title>
        {track}
        <path
          d={wedge(hub + 4, r1, a0, a1)}
          fill={m.abstains ? 'url(#jury-hatch)' : over ? 'url(#jury-hot)' : 'url(#jury-cool)'}
          filter={over ? 'url(#jury-glow)' : undefined}
        />
        <circle cx={lx} cy={ly} r={4} fill="#1e293b" stroke={view.level_on ? '#334155' : '#1e293b'} />
        {light > 0.01 && (
          <circle cx={lx} cy={ly} r={4} fill="#e879f9" opacity={Math.min(1, light)} filter="url(#jury-glow)" />
        )}
      </g>
    )
  }
  const [bx0, by0] = polar(barAt, 180)
  const [bx1, by1] = polar(barAt, 0)
  const oldest = view.models[0]
  const newest = view.models[view.models.length - 1]
  return (
    <svg
      viewBox="0 0 600 330"
      className="w-full"
      role="img"
      aria-label={`${view.models.length} of ${seats} models: ${word}, ${agreement}`}
    >
      <defs>
        <radialGradient id="jury-hot" cx={cx} cy={cy} r={rim} gradientUnits="userSpaceOnUse">
          <stop offset="0.3" stopColor="#f59e0b" />
          <stop offset="0.7" stopColor="#f97316" />
          <stop offset="1" stopColor="#ef4444" />
        </radialGradient>
        <radialGradient id="jury-cool" cx={cx} cy={cy} r={rim} gradientUnits="userSpaceOnUse">
          <stop offset="0.3" stopColor="#1e3a5f" />
          <stop offset="1" stopColor="#5b7bb0" />
        </radialGradient>
        <pattern id="jury-hatch" width="5" height="5" patternUnits="userSpaceOnUse" patternTransform="rotate(45)">
          <rect width="5" height="5" fill="#1e293b" />
          <line x1="0" y1="0" x2="0" y2="5" stroke="#475569" strokeWidth="2" />
        </pattern>
        <filter id="jury-glow" x="-50%" y="-50%" width="200%" height="200%">
          <feGaussianBlur stdDeviation="4" result="blur" />
          <feMerge>
            <feMergeNode in="blur" />
            <feMergeNode in="SourceGraphic" />
          </feMerge>
        </filter>
        <filter id="jury-text-glow" x="-30%" y="-60%" width="160%" height="220%">
          <feGaussianBlur stdDeviation="5" result="blur" />
          <feMerge>
            <feMergeNode in="blur" />
            <feMergeNode in="SourceGraphic" />
          </feMerge>
        </filter>
      </defs>
      {Array.from({ length: seats }, (_, i) => bar(view.models[i], i))}
      <path
        d={`M ${bx0} ${by0} A ${barAt} ${barAt} 0 0 1 ${bx1} ${by1}`}
        fill="none"
        stroke="#f43f5e"
        strokeOpacity={0.6}
        strokeDasharray="4 5"
      />
      <text x={bx1 - 2} y={by1 + 14} textAnchor="end" className="fill-rose-400/80 text-[11px]">
        bar
      </text>
      <text x={polar(rim + 2, 180)[0]} y={cy + 20} textAnchor="start" className="fill-slate-500 text-[11px]">
        {oldest ? `oldest, ${hoursAgo(view.at, oldest.to)} ago` : ''}
      </text>
      <text x={polar(rim + 2, 0)[0]} y={cy + 20} textAnchor="end" className="fill-slate-500 text-[11px]">
        {newest ? `newest, ${hoursAgo(view.at, newest.to)} ago` : ''}
      </text>
      <circle cx={cx} cy={cy} r={hub} fill="#0b1324" stroke="#1e293b" strokeWidth={2} />
      <g key={view.key} className="motion-fade">
        <text
          x={cx}
          y={cy - 22}
          textAnchor="middle"
          fill={wordColour}
          filter={word === 'calm' ? undefined : 'url(#jury-text-glow)'}
          fontSize={wordSize(word)}
          className="font-semibold"
        >
          {word}
        </text>
        {lines.map((l, i) => (
          <text
            key={l.text}
            x={cx}
            y={cy - 4 + i * 14}
            textAnchor="middle"
            className={`text-[10.5px] ${l.on ? (l === levelLine ? 'fill-fuchsia-300' : 'fill-amber-300') : 'fill-slate-400'}`}
          >
            {l.text}
          </text>
        ))}
        {abstains > 0 && (
          <text x={cx} y={cy + 24} textAnchor="middle" className="fill-slate-500 text-[10px]">
            {abstains} abstain{abstains === 1 ? 's' : ''}
          </text>
        )}
      </g>
    </svg>
  )
}

/** The models' ranges merged where they overlap, lowest first, with how many models each holds. */
export function rangeGroups(models: JuryModel[]): { lo: number; hi: number; n: number }[] {
  const out: { lo: number; hi: number; n: number }[] = []
  for (const m of [...models].sort((a, b) => a.lo - b.lo)) {
    const last = out[out.length - 1]
    if (last && m.lo <= last.hi) {
      last.hi = Math.max(last.hi, m.hi)
      last.n++
    } else {
      out.push({ lo: m.lo, hi: m.hi, n: 1 })
    }
  }
  return out
}

const span = (lo: number, hi: number) => (lo === hi ? formatCompact(lo) : `${formatCompact(lo)}–${formatCompact(hi)}`)

// LevelChart: the series over its training window against every model's usual range, each shaded faintly, so they
// darken where more models agree, with the margin the level check allows around it fainter still; the trial's start
// marked; the axis' ends, the value now and, on hover, any sample labelled. The level check asks whether the value is
// beyond every range's margin, which this shows as a line clear of all the shading.
function LevelChart({ view, tz }: { view: JuryView; tz: string }) {
  return view.values.length < 2 ? null : <Chart view={view} tz={tz} />
}

function Chart({ view, tz }: { view: JuryView; tz: string }) {
  const [hover, setHover] = useState<number>()
  const clipId = `jury-clip-${useId().replace(/[^\w-]/g, '')}`
  const pts = view.values
  const w = 600
  const h = 100
  const xs = pts.map((p) => p.x)
  const floor = Math.min(...xs, ...view.models.map((m) => m.lo))
  let lo = Math.min(floor, ...view.models.map((m) => m.tol_lo))
  let hi = Math.max(...xs, ...view.models.map((m) => m.tol_hi))
  const pad = (hi - lo) * 0.08 || Math.abs(hi) * 0.05 || 1
  // Padding gives the line room, and the margins are drawn, but a series that can't go negative stays above 0.
  lo = floor >= 0 ? Math.max(0, lo - pad) : lo - pad
  hi += pad
  const t0 = Date.parse(pts[0]!.t)
  const t1 = Date.parse(pts[pts.length - 1]!.t)
  // The axes ease to a new sample's, so the line slides along; a new series takes its own at once.
  const axes = [t0, t1, lo, hi]
  const [s0, s1, slo, shi] = useTween(axes, { restart: view.key, start: (i) => axes[i] ?? 0, ms: 600 })
  // A new series' line is drawn in from the left.
  const [drawn] = useTween([w], { restart: view.key, ms: 900 })
  const x = (t: number) => ((t - s0!) / (s1! - s0! || 1)) * w
  const y = (v: number) => h - ((v - slo!) / (shi! - slo! || 1)) * h
  const pct = (v: number) => `${((y(v) / h) * 100).toFixed(1)}%`
  const d = pts.map((p, i) => `${i ? 'L' : 'M'} ${x(Date.parse(p.t)).toFixed(1)} ${y(p.x).toFixed(1)}`).join(' ')
  const unusual = view.verdict.kmeans || view.verdict.level
  const since = view.since ? Date.parse(view.since) : NaN
  const trial = since >= t0 && since <= t1 ? x(since) : undefined
  const now = pts[pts.length - 1]!
  const shown = hover === undefined ? undefined : pts[hover]
  const groups = rangeGroups(view.models)
  return (
    <figure className="space-y-1">
      <div className="flex">
        <div className="relative w-10 shrink-0 text-right text-[10px] text-slate-500">
          <span className="absolute top-0 right-1.5">{formatCompact(hi)}</span>
          <span className="absolute right-1.5 bottom-0">{formatCompact(lo)}</span>
        </div>
        <div
          className="relative min-w-0 flex-1"
          onMouseMove={(e) => {
            const r = e.currentTarget.getBoundingClientRect()
            const f = Math.min(1, Math.max(0, (e.clientX - r.left) / r.width))
            const at = t0 + f * (t1 - t0)
            let best = 0
            pts.forEach((p, i) => {
              if (Math.abs(Date.parse(p.t) - at) < Math.abs(Date.parse(pts[best]!.t) - at)) best = i
            })
            setHover(best)
          }}
          onMouseLeave={() => setHover(undefined)}
        >
          <svg
            viewBox={`0 0 ${w} ${h}`}
            className="h-24 w-full"
            preserveAspectRatio="none"
            role="img"
            aria-label={`its values over ${hoursAgo(now.t, pts[0]!.t)}, ${formatCompact(now.x)} now, against ${view.models.length} usual ranges: ${groups.map((g) => span(g.lo, g.hi)).join(', ')}`}
          >
            <defs>
              <clipPath id={clipId}>
                <path d={`M 0 0 H ${(drawn ?? w).toFixed(1)} V ${h} H 0 Z`} />
              </clipPath>
            </defs>
            <g key={view.key} className="motion-fade">
              {view.models.map((m, i) => (
                <g key={i}>
                  <rect
                    x={0}
                    y={y(m.tol_hi)}
                    width={w}
                    height={Math.max(0.75, y(m.tol_lo) - y(m.tol_hi))}
                    fill="#14b8a6"
                    opacity={0.035}
                  />
                  <rect
                    x={0}
                    y={y(m.hi)}
                    width={w}
                    height={Math.max(0.75, y(m.lo) - y(m.hi))}
                    fill="#14b8a6"
                    opacity={0.09}
                  />
                </g>
              ))}
            </g>
            {trial !== undefined && (
              <line
                x1={trial}
                x2={trial}
                y1={0}
                y2={h}
                stroke="#fb7185"
                strokeDasharray="3 3"
                vectorEffect="non-scaling-stroke"
              />
            )}
            <path
              d={d}
              clipPath={`url(#${clipId})`}
              fill="none"
              stroke={unusual ? '#fbbf24' : '#93c5fd'}
              strokeWidth={1.5}
              vectorEffect="non-scaling-stroke"
            />
            {shown && (
              <line
                x1={x(Date.parse(shown.t))}
                x2={x(Date.parse(shown.t))}
                y1={0}
                y2={h}
                stroke="#cbd5e1"
                strokeOpacity={0.5}
                vectorEffect="non-scaling-stroke"
              />
            )}
          </svg>
          {trial !== undefined && (
            <span
              className="pointer-events-none absolute top-0 text-[10px] text-rose-300"
              style={{ left: `calc(${((trial / w) * 100).toFixed(1)}% + 3px)` }}
            >
              on trial
            </span>
          )}
          {shown && (
            <span className="pointer-events-none absolute top-0 left-1/2 -translate-x-1/2 rounded bg-slate-900/90 px-1.5 font-mono text-[11px] text-slate-100 ring-1 ring-slate-700">
              {formatClock(shown.t, tz)} · {formatNumber(shown.x)}
            </span>
          )}
        </div>
        <div className="relative w-16 shrink-0">
          <span
            className="absolute left-1.5 -translate-y-1/2 font-mono text-[11px] whitespace-nowrap text-slate-100"
            style={{ top: pct(now.x) }}
          >
            {formatCompact(now.x)} now
          </span>
        </div>
      </div>
      <div className="mr-16 ml-10 flex justify-between text-[11px] text-slate-500">
        <span>{formatClock(pts[0]!.t, tz)}</span>
        <span>{formatClock(now.t, tz)}</span>
      </div>
      <figcaption className="text-[11px] text-slate-400">
        Usual ranges, each model’s shaded, and lighter around it the margin the check allows:{' '}
        {groups.slice(0, 3).map((g, i) => (
          <span key={i}>
            {i > 0 && ', '}
            <span className="font-mono text-slate-300">{span(g.lo, g.hi)}</span> ({g.n} {g.n === 1 ? 'model' : 'models'}
            )
          </span>
        ))}
        {groups.length > 3 && ` and ${groups.length - 3} more`}
        {!view.level_on && '; the level check counts once the models span a day'}.
      </figcaption>
    </figure>
  )
}

const whyText: Record<JuryView['why'], string> = {
  pinned: 'pinned',
  newest: 'autopilot, the newest unusual series',
  hottest: 'autopilot, the hottest lit series',
  tour: 'autopilot, touring calm series',
}

export default function Jury({ view, tz, onUnpin }: { view: JuryView; tz: string; onUnpin?: () => void }) {
  const v = view.verdict
  const [how, setHow] = useState(false)
  const minutes = view.since ? Math.max(1, Math.round((Date.parse(view.at) - Date.parse(view.since)) / 60_000)) : 0
  return (
    <section aria-label="Jury" className="space-y-2">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h2 className="flex items-baseline gap-2">
          <span className="text-base font-semibold tracking-tight text-slate-100">Jury</span>
          <span className="text-xs text-slate-500">{view.models.length} models judge this series</span>
          <button
            type="button"
            onClick={() => setHow(!how)}
            aria-expanded={how}
            className="text-xs text-violet-300/90 hover:text-violet-200"
          >
            {how ? 'Hide how it decides' : 'How it decides'}
          </button>
        </h2>
        <span className="flex items-center gap-2 rounded-full bg-slate-900/80 px-2.5 py-0.5 text-xs text-slate-300 ring-1 ring-slate-700/60">
          <span
            className={`size-1.5 rounded-full ${view.why === 'pinned' ? 'bg-violet-400' : 'animate-pulse bg-emerald-400'}`}
          />
          {whyText[view.why]}
          {view.why === 'pinned' && onUnpin && (
            <button type="button" onClick={onUnpin} className="text-violet-300 hover:text-violet-200">
              back to autopilot
            </button>
          )}
        </span>
      </div>
      <div>
        <Link
          to={seriesLink(view.key)}
          className="font-mono text-lg break-all text-slate-50 underline decoration-slate-600 underline-offset-4 hover:text-violet-200 hover:decoration-violet-300"
          title="This series in detail"
        >
          {view.family}
        </Link>
        {view.name && view.name.length > 0 && (
          <div
            className="font-mono text-sm break-all text-slate-200"
            title="The labels that tell this series from the others of its family on its entity"
          >
            {view.name.map((l, i) => (
              <span key={l.label}>
                {i > 0 && <span className="text-slate-600"> · </span>}
                <span className="text-slate-500">{l.label}=</span>
                {l.value}
              </span>
            ))}
          </div>
        )}
        <div className="flex flex-wrap gap-x-3 text-xs text-slate-400">
          <span>{view.entity}</span>
          <span className="text-slate-500">{view.kind}</span>
          {view.anomalous && view.since && (
            <span className="text-rose-300">
              on trial for {minutes} min, anomalous since {formatClock(view.since, tz)}
            </span>
          )}
          <span className="font-mono text-slate-300">
            {formatNumber(view.value)} at {formatClock(view.at, tz)}
          </span>
        </div>
      </div>
      <Fan view={view} />
      {how && (
        <div className="rounded-md bg-slate-900/70 p-3 ring-1 ring-slate-800">
          <HowModelsDecide jury />
        </div>
      )}
      <div className="flex flex-wrap gap-x-4 text-xs text-slate-400">
        <span>
          unusual by: <span className="text-slate-200">{decided(v) === 'calm' ? 'neither check' : decided(v)}</span>
        </span>
        <span>shape: {shapeCount(v)}</span>
        <span>level: {levelCount(v, view.models.length, view.level_on)}</span>
      </div>
      <div>
        <div className="mb-1 flex flex-wrap justify-between gap-x-3 text-[11px] text-slate-500">
          <span>its last {view.tape.length} samples, a column each</span>
          <span className="flex gap-2.5" aria-label="what each column's colour means">
            {tapeLegend.map(([c, label]) => (
              <span key={c} className="flex items-center gap-1">
                <span className="inline-block size-2 rounded-sm" style={{ background: tapeColours[c] }} />
                {label}
              </span>
            ))}
          </span>
        </div>
        <svg
          viewBox={`0 0 ${Math.max(view.tape.length, 1) * 6} 14`}
          className="h-3.5 w-full"
          preserveAspectRatio="none"
          aria-hidden
        >
          <g key={view.key} className="motion-fade">
            <g key={view.at} className="motion-tape">
              {[...view.tape].map((c, i) => (
                <rect
                  key={i}
                  x={i * 6}
                  y={c === 'c' ? 8 : 0}
                  width={5}
                  height={c === 'c' ? 6 : 14}
                  rx={1}
                  fill={tapeColours[c] ?? '#1e293b'}
                />
              ))}
            </g>
          </g>
        </svg>
        <div className="mt-2">
          <LevelChart view={view} tz={tz} />
        </div>
      </div>
    </section>
  )
}
