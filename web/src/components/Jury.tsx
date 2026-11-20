import { useState } from 'react'
import type { JuryModel, JuryView } from '../api/types'
import { formatClock, formatNumber } from '../lib/format'
import { decided, levelCount, shapeCount } from '../lib/verdict'
import HowModelsDecide from './HowModelsDecide'

// The jury: one series' models at work on its newest sample, as a fan of bars, oldest on the left. Each bar's
// length is a model's distance against its bar, which the dashed ring marks; past it, the bar burns amber to red.
// A lamp on the rim lights when the value is outside that model's range. The k-means bit sets when every model that
// votes is past its bar, the level bit when the value is outside every range: the hub gives both checks' counts, the
// one that decided first, so a level anomaly with no bar passed doesn't read as a contradiction.

/** A bar's full length is this many times its bar. */
const gaugeMax = 3
const cx = 300
const cy = 292
const hub = 66
const rim = 250
const barAt = hub + 4 + (rim - hub - 4) / gaugeMax

const tapeColours: Record<string, string> = { c: '#1e293b', k: '#f59e0b', l: '#d946ef', b: '#f43f5e' }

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
    const ratio = m.abstains ? 0.12 : Math.min(m.ratio, gaugeMax)
    const r1 = hub + 4 + (rim - hub - 4) * (ratio / gaugeMax)
    const over = !m.abstains && m.ratio >= 1
    const [lx, ly] = polar(rim + 11, mid)
    const lamp = view.level_on && m.level >= 1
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
        <circle
          cx={lx}
          cy={ly}
          r={4}
          fill={lamp ? '#e879f9' : '#1e293b'}
          stroke={view.level_on ? '#334155' : '#1e293b'}
          filter={lamp ? 'url(#jury-glow)' : undefined}
        />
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
      <text
        x={cx}
        y={cy - 22}
        textAnchor="middle"
        fill={wordColour}
        filter={word === 'calm' ? undefined : 'url(#jury-text-glow)'}
        className="text-[22px] font-semibold"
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
    </svg>
  )
}

function Sparkline({ view }: { view: JuryView }) {
  const w = 600
  const h = 64
  const xs = view.values.map((p) => p.x)
  if (xs.length < 2) return null
  const lo = Math.min(...xs, view.band[0])
  const hi = Math.max(...xs, view.band[1])
  const span = hi - lo || 1
  const y = (v: number) => h - 4 - ((v - lo) / span) * (h - 8)
  const step = w / (xs.length - 1)
  const d = xs.map((v, i) => `${i ? 'L' : 'M'} ${(i * step).toFixed(1)} ${y(v).toFixed(1)}`).join(' ')
  const unusual = view.verdict.kmeans || view.verdict.level
  const tone = unusual ? '#f59e0b' : '#60a5fa'
  return (
    <svg
      viewBox={`0 0 ${w} ${h}`}
      className="h-16 w-full"
      preserveAspectRatio="none"
      aria-label="the newest values against the usual range"
    >
      <defs>
        <linearGradient id="spark-fill" x1="0" y1="0" x2="0" y2="1">
          <stop offset="0" stopColor={tone} stopOpacity={0.25} />
          <stop offset="1" stopColor={tone} stopOpacity={0} />
        </linearGradient>
      </defs>
      <rect
        x={0}
        y={y(view.band[1])}
        width={w}
        height={Math.max(1, y(view.band[0]) - y(view.band[1]))}
        fill="#14b8a6"
        opacity={0.12}
      />
      <path d={`${d} L ${w} ${h} L 0 ${h} Z`} fill="url(#spark-fill)" />
      <path
        d={d}
        fill="none"
        stroke={unusual ? '#fbbf24' : '#93c5fd'}
        strokeWidth={1.5}
        vectorEffect="non-scaling-stroke"
      />
    </svg>
  )
}

const whyText: Record<JuryView['why'], string> = {
  pinned: 'pinned',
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
        <div className="font-mono text-lg break-all text-slate-50">{view.family}</div>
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
        <div className="mb-1 flex justify-between text-[11px] text-slate-500">
          <span>its last {view.tape.length} samples, a column each</span>
          <span>usual range shaded</span>
        </div>
        <svg
          viewBox={`0 0 ${Math.max(view.tape.length, 1) * 6} 14`}
          className="h-3.5 w-full"
          preserveAspectRatio="none"
          aria-hidden
        >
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
        </svg>
        <Sparkline view={view} />
      </div>
    </section>
  )
}
