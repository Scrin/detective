import { useEffect, useMemo, useRef, useState } from 'react'
import { usePixel } from '../api/queries'
import type { WallDisplay, WallFrame, WallLayout } from '../api/types'
import { useReducedMotion } from '../lib/motion'
import {
  baseColour,
  coreColour,
  css,
  decodePixels,
  describePixel,
  heat,
  lit,
  litColour,
  newSignals,
  pixelAt,
  pixelHues,
  placeWall,
  stateText,
  wallGroups,
  type RGB,
} from '../lib/wall'

// The LED wall: one light a modelled series, by group, job and family, lit when its newest sample was unusual, calm
// in its job's hue. A lit light burns white-hot and blooms; after it goes dark it keeps an afterglow for minutes, so a
// short flare stays in view. Groups, a label's values as the display has it, sit on panels of their own; one with an
// open signal is outlined, glowing, and a signal that opens sends a ring out from its panel once. The jury's series is on trial, bracketed, the crosshair gliding to it when the jury moves
// on; the other series of its family on its entity, the series a metricml signal would be about, are outlined, the lit
// ones pulsing. With reduced motion, the crosshair moves at once and nothing pulses.
//
// It draws in layers: the unlit wall is drawn once a frame of data, and copied each tick; only the lights that glow
// are drawn each tick, cores on the wall and halos on a glow layer that's added on blurred twice, tight and wide.

/** The afterglow's half-life, in seconds. */
const halfLife = 120
/** A new light's flash fades this fast, in seconds. */
const flashFor = 0.6
/** Ticks a second. */
const fps = 30
/** How fast the crosshair glides to a new series: its time constant, in seconds. */
const glide = 0.14
/** How long a signal's ring takes to spread out from its panel, in seconds. */
const burstFor = 1.6

const panelFill = '#0b1324'
const panelEdge = 'rgba(148, 163, 184, 0.10)'
const ink = '#94a3b8'

interface Hover {
  pixel: number
  x: number
  y: number
}

/** A canvas the size of the wall in device pixels, for a layer. */
function layer(w: number, h: number, dpr: number): HTMLCanvasElement {
  const c = document.createElement('canvas')
  c.width = Math.max(1, Math.round(w * dpr))
  c.height = Math.max(1, Math.round(h * dpr))
  c.getContext('2d')?.scale(dpr, dpr)
  return c
}

function brackets(ctx: CanvasRenderingContext2D, x: number, y: number, w: number, h: number, arm: number) {
  ctx.beginPath()
  for (const [cx, cy, dx, dy] of [
    [x, y, 1, 1],
    [x + w, y, -1, 1],
    [x, y + h, 1, -1],
    [x + w, y + h, -1, -1],
  ] as const) {
    ctx.moveTo(cx + dx * arm, cy)
    ctx.lineTo(cx, cy)
    ctx.lineTo(cx, cy + dy * arm)
  }
  ctx.stroke()
}

export default function LedWall({
  display,
  layout,
  frame,
  marked,
  markedName,
  onPick,
  height = 560,
}: {
  /** The display the layout is of, for the hover card's series. */
  display: WallDisplay
  layout: WallLayout
  frame: WallFrame
  /** The jury's pixel, on trial, and its series' name in a word, for the caption. */
  marked?: number
  markedName?: string
  /** A click on a pixel picks it for the jury. */
  onPick?: (pixel: number) => void
  height?: number
}) {
  const box = useRef<HTMLDivElement>(null)
  const canvas = useRef<HTMLCanvasElement>(null)
  const [width, setWidth] = useState(960)
  const [hover, setHover] = useState<Hover>()
  const pixels = useMemo(() => decodePixels(frame.pixels), [frame.pixels])
  const placement = useMemo(() => placeWall(layout, width, height), [layout, width, height])
  const signalled = useMemo(() => {
    const m = new Map<string, boolean>()
    for (const s of frame.signals) m.set(s.group, (m.get(s.group) ?? false) || s.open)
    return m
  }, [frame.signals])
  const reduce = useReducedMotion()
  const groups = useMemo(() => wallGroups(layout), [layout])
  const hues = useMemo(() => pixelHues(layout), [layout])
  // The jury's series' peers: its family's other series on its entity.
  const peers = useMemo(() => {
    if (marked === undefined || marked < 0 || marked >= groups.of.length) return []
    const g = groups.of[marked]
    const out: number[] = []
    for (let i = 0; i < groups.of.length; i++) if (i !== marked && groups.of[i] === g) out.push(i)
    return out
  }, [groups, marked])
  // When each group's signal opened, for its ring; the signals the frame before had.
  const bursts = useRef(new Map<string, number>())
  const signalsBefore = useRef<WallFrame['signals'] | undefined>(undefined)
  useEffect(() => {
    for (const s of newSignals(signalsBefore.current, frame.signals)) bursts.current.set(s.group, performance.now())
    signalsBefore.current = frame.signals
  }, [frame.signals])
  // Where the crosshair is drawn, gliding to the jury's series.
  const cross = useRef<{ x: number; y: number; s: number } | undefined>(undefined)
  const litBy = useMemo(() => {
    const n = new Map<string, number>()
    for (const b of placement.blocks) {
      let k = 0
      for (let i = b.first; i < b.first + b.count; i++) if (lit(pixels[i] ?? 0)) k++
      n.set(b.group, k)
    }
    return n
  }, [placement, pixels])

  // Each light's glow (1 while lit, fading after), its flash when it lights, and its colour, outside React's
  // state: the drawing loop reads them every tick.
  const glow = useRef(new Float32Array(0))
  const flash = useRef(new Float32Array(0))
  const hot = useRef<RGB[]>([])
  const glowing = useRef(new Set<number>())
  useEffect(() => {
    if (glow.current.length !== pixels.length) {
      glow.current = new Float32Array(pixels.length)
      flash.current = new Float32Array(pixels.length)
      hot.current = Array.from({ length: pixels.length }, () => [0, 0, 0] as RGB)
      glowing.current.clear()
    }
    for (let i = 0; i < pixels.length; i++) {
      if (!lit(pixels[i]!)) continue
      if (glow.current[i]! < 0.95) flash.current[i] = 1
      glow.current[i] = 1
      hot.current[i] = litColour(pixels[i]!)
      glowing.current.add(i)
    }
  }, [pixels])

  useEffect(() => {
    const el = box.current
    if (!el || typeof ResizeObserver !== 'function') return
    const ro = new ResizeObserver(([e]) => e && setWidth(Math.max(240, Math.floor(e.contentRect.width))))
    ro.observe(el)
    return () => ro.disconnect()
  }, [])

  // The unlit wall: panels, their headers and every light at rest, drawn once a frame of data.
  const base = useMemo(() => {
    if (typeof document === 'undefined') return undefined
    const dpr = window.devicePixelRatio || 1
    const c = layer(width, height, dpr)
    const ctx = c.getContext('2d')
    if (!ctx) return undefined
    for (const b of placement.blocks) {
      const r = b.rect
      ctx.fillStyle = panelFill
      ctx.beginPath()
      ctx.roundRect(r.x - 3, r.y - 2, r.w + 6, r.h + 4, 4)
      ctx.fill()
      ctx.strokeStyle = panelEdge
      ctx.lineWidth = 1
      ctx.stroke()
      if (b.label) {
        ctx.textBaseline = 'middle'
        ctx.font = '600 11px ui-sans-serif, system-ui, sans-serif'
        ctx.fillStyle = '#cbd5e1'
        ctx.fillText(b.title, r.x + 1, r.y + 7, r.w * 0.6)
        const n = litBy.get(b.group) ?? 0
        ctx.textAlign = 'right'
        ctx.font = '500 10px ui-sans-serif, system-ui, sans-serif'
        ctx.fillStyle = n > 0 ? '#fbbf24' : ink
        ctx.fillText(n > 0 ? `${n} lit` : b.count.toLocaleString('en'), r.x + r.w - 1, r.y + 7)
        ctx.textAlign = 'left'
        ctx.fillStyle = 'rgba(148, 163, 184, 0.18)'
        ctx.fillRect(r.x, r.y + 14, Math.min(r.w, 28), 1)
      }
      for (let i = b.first; i < b.first + b.count; i++) {
        const s = placement.size[i]!
        const gap = s >= 4 ? 1 : 0
        // A fixed jitter per light, from its index, so the wall has the texture of real LEDs.
        const jitter = (((i * 2654435761) >>> 0) % 1000) / 500 - 1
        ctx.fillStyle = css(baseColour(pixels[i]!, hues[i] ?? 0, jitter))
        ctx.fillRect(placement.x[i]!, placement.y[i]!, s - gap, s - gap)
      }
    }
    return c
  }, [placement, pixels, litBy, hues, width, height])

  useEffect(() => {
    const c = canvas.current
    const ctx = c?.getContext('2d')
    if (!c || !ctx || !base) return
    const dpr = window.devicePixelRatio || 1
    c.width = Math.round(width * dpr)
    c.height = Math.round(height * dpr)
    ctx.setTransform(dpr, 0, 0, dpr, 0, 0)
    const cell = Math.max(
      2,
      placement.blocks.reduce((m, b) => Math.max(m, b.size), 0),
    )
    // The glow: a soft disc of light a few lights wide, one sprite a colour, stamped on additively for each light
    // that glows. Stamping is cheap, so a wall of thousands of lit lights still keeps up.
    const radius = cell * 3.2
    const sprites = new Map<string, HTMLCanvasElement>()
    const sprite = (colour: RGB) => {
      const key = css(colour)
      let sp = sprites.get(key)
      if (!sp) {
        const d = Math.ceil(radius * 2 * dpr)
        sp = document.createElement('canvas')
        sp.width = sp.height = d
        const sc = sp.getContext('2d')
        if (sc) {
          const g = sc.createRadialGradient(d / 2, d / 2, 0, d / 2, d / 2, d / 2)
          g.addColorStop(0, css(colour, 0.95))
          g.addColorStop(0.1, css(colour, 0.75))
          g.addColorStop(0.3, css(colour, 0.28))
          g.addColorStop(0.6, css(colour, 0.07))
          g.addColorStop(1, css(colour, 0))
          sc.fillStyle = g
          sc.fillRect(0, 0, d, d)
        }
        sprites.set(key, sp)
      }
      return sp
    }
    let last = performance.now()
    let due = 0
    let raf = 0
    const draw = (now: number) => {
      raf = requestAnimationFrame(draw)
      if (now < due) return
      due = now + 1000 / fps
      const dt = (now - last) / 1000
      last = now
      const fade = Math.pow(0.5, dt / halfLife)
      const flashFade = Math.exp(-dt / flashFor)

      ctx.clearRect(0, 0, width, height)
      ctx.drawImage(base, 0, 0, width, height)

      const g = glow.current
      const f = flash.current
      const shown: number[] = []
      for (const i of glowing.current) {
        if (!lit(pixels[i] ?? 0)) g[i] = g[i]! * fade
        f[i] = f[i]! * flashFade
        if (g[i]! < 0.015) glowing.current.delete(i)
        else shown.push(i)
      }
      // The glow first, added on: wider and brighter for a moment when a light comes on.
      ctx.save()
      ctx.globalCompositeOperation = 'lighter'
      for (const i of shown) {
        const v = g[i]!
        const s = placement.size[i]!
        const r = radius * (0.55 + 0.45 * v) * (1 + f[i]! * 0.8)
        ctx.globalAlpha = Math.min(1, v * 0.8 + f[i]! * 0.6)
        ctx.drawImage(sprite(hot.current[i]!), placement.x[i]! + s / 2 - r, placement.y[i]! + s / 2 - r, r * 2, r * 2)
      }
      ctx.restore()
      // Then the cores: white-hot while lit, cooling to their colour as they fade.
      for (const i of shown) {
        const v = g[i]!
        const s = placement.size[i]!
        const gap = s >= 4 ? 1 : 0
        ctx.fillStyle = css(coreColour(hot.current[i]!, v), Math.min(1, 0.3 + v))
        ctx.fillRect(placement.x[i]!, placement.y[i]!, s - gap, s - gap)
      }

      // Groups with an open signal: a glowing outline, red with brackets when the signal opened a candidate of its own.
      const pulse = 0.6 + 0.4 * Math.sin(now / 420)
      for (const b of placement.blocks) {
        const open = signalled.get(b.group)
        if (open === undefined) continue
        const r = b.rect
        ctx.save()
        ctx.shadowColor = open ? 'rgba(255, 64, 48, 0.9)' : 'rgba(167, 139, 250, 0.8)'
        ctx.shadowBlur = 12 * pulse
        ctx.strokeStyle = open
          ? `rgba(255, 90, 70, ${0.55 + 0.45 * pulse})`
          : `rgba(167, 139, 250, ${0.35 + 0.35 * pulse})`
        ctx.lineWidth = open ? 1.5 : 1
        ctx.beginPath()
        ctx.roundRect(r.x - 4, r.y - 3, r.w + 8, r.h + 6, 4)
        ctx.stroke()
        if (open) {
          ctx.lineWidth = 2.5
          brackets(ctx, r.x - 6, r.y - 5, r.w + 12, r.h + 10, Math.min(18, r.w / 4))
        }
        ctx.restore()
      }

      // A signal that just opened: a ring spreading out from its group's panel, once.
      for (const [group, began] of bursts.current) {
        const age = (now - began) / 1000
        const b = placement.blocks.find((x) => x.group === group)
        if (reduce || age > burstFor || !b) {
          bursts.current.delete(group)
          continue
        }
        const k = age / burstFor
        const grow = 4 + 26 * (1 - Math.pow(1 - k, 3))
        const r = b.rect
        ctx.save()
        ctx.strokeStyle = `rgba(196, 181, 253, ${(1 - k) * 0.9})`
        ctx.shadowColor = 'rgba(167, 139, 250, 0.9)'
        ctx.shadowBlur = 18 * (1 - k)
        ctx.lineWidth = 2
        ctx.beginPath()
        ctx.roundRect(r.x - grow, r.y - grow, r.w + grow * 2, r.h + grow * 2, 6 + grow / 2)
        ctx.stroke()
        ctx.fillStyle = `rgba(167, 139, 250, ${0.08 * (1 - k)})`
        ctx.fillRect(r.x, r.y, r.w, r.h)
        ctx.restore()
      }

      // The jury's series' peers: outlined, the lit ones pulsing.
      if (peers.length > 0) {
        const beat = reduce ? 1 : 0.5 + 0.5 * Math.sin(now / 280)
        ctx.save()
        ctx.lineWidth = 1
        for (const i of peers) {
          const s = placement.size[i]!
          const on = lit(pixels[i] ?? 0)
          ctx.strokeStyle = on ? `rgba(248, 250, 252, ${0.35 + 0.5 * beat})` : 'rgba(226, 232, 240, 0.1)'
          ctx.strokeRect(placement.x[i]! - 1.5, placement.y[i]! - 1.5, s + 2, s + 2)
        }
        ctx.restore()
      }

      // The jury's series, on trial: brackets, a faint crosshair and its family's name, gliding to a new series.
      if (marked !== undefined && marked >= 0 && marked < pixels.length) {
        const to = { x: placement.x[marked]!, y: placement.y[marked]!, s: placement.size[marked]! }
        const c = cross.current
        if (!c || reduce) cross.current = to
        else {
          const k = 1 - Math.exp(-dt / glide)
          c.x += (to.x - c.x) * k
          c.y += (to.y - c.y) * k
          c.s += (to.s - c.s) * k
          if (Math.abs(to.x - c.x) < 0.3 && Math.abs(to.y - c.y) < 0.3) cross.current = to
        }
        const { x, y, s } = cross.current!
        ctx.save()
        ctx.strokeStyle = 'rgba(226, 232, 240, 0.16)'
        ctx.lineWidth = 1
        ctx.beginPath()
        ctx.moveTo(x + s / 2, 0)
        ctx.lineTo(x + s / 2, height)
        ctx.moveTo(0, y + s / 2)
        ctx.lineTo(width, y + s / 2)
        ctx.stroke()
        ctx.strokeStyle = '#f8fafc'
        ctx.shadowColor = 'rgba(248, 250, 252, 0.8)'
        ctx.shadowBlur = 6
        ctx.lineWidth = 1.5
        brackets(ctx, x - 4, y - 4, s + 7, s + 7, Math.max(3, s / 2))
        const what = describePixel(layout, marked)
        if (what) {
          const label = `on trial: ${what.family}${markedName ? ` · ${markedName}` : ''}`
          ctx.font = '500 11px ui-sans-serif, system-ui, sans-serif'
          const tw = ctx.measureText(label).width
          const lx = Math.min(x + s + 10, width - tw - 12)
          const ly = Math.max(y - 8, 10)
          ctx.shadowBlur = 0
          ctx.fillStyle = 'rgba(2, 6, 23, 0.82)'
          ctx.fillRect(lx - 6, ly - 9, tw + 12, 18)
          ctx.fillStyle = '#f43f5e'
          ctx.fillRect(lx - 6, ly - 9, 2, 18)
          ctx.fillStyle = '#f1f5f9'
          ctx.textBaseline = 'middle'
          ctx.fillText(label, lx, ly)
        }
        ctx.restore()
      }
    }
    raf = requestAnimationFrame(draw)
    return () => cancelAnimationFrame(raf)
  }, [base, placement, pixels, signalled, marked, markedName, layout, width, height, peers, reduce])

  const at = (e: React.MouseEvent) => {
    const r = e.currentTarget.getBoundingClientRect()
    return {
      pixel: pixelAt(placement, e.clientX - r.left, e.clientY - r.top),
      x: e.clientX - r.left,
      y: e.clientY - r.top,
    }
  }
  const hovered = hover && hover.pixel >= 0 ? describePixel(layout, hover.pixel) : undefined
  const hp = hover ? pixels[hover.pixel] : undefined
  // The hovered series' name, which the layout doesn't hold: asked for once the pointer rests on a pixel a moment.
  const [settled, setSettled] = useState<number>()
  const hoverPixel = hover?.pixel
  useEffect(() => {
    const t = setTimeout(() => setSettled(hoverPixel !== undefined && hoverPixel >= 0 ? hoverPixel : undefined), 150)
    return () => clearTimeout(t)
  }, [hoverPixel])
  const named = usePixel(display, settled === undefined ? undefined : layout.version, settled)
  const hoveredName =
    named.data && named.data.layout === layout.version && named.data.pixel === hoverPixel ? named.data.name : undefined

  return (
    <div ref={box} className="relative w-full" style={{ height }}>
      <canvas
        ref={canvas}
        style={{ width, height }}
        className="block cursor-crosshair"
        role="img"
        aria-label={`LED wall: ${frame.ticker.series} series, ${frame.ticker.lit} lit now`}
        onMouseMove={(e) => setHover(at(e))}
        onMouseLeave={() => setHover(undefined)}
        onClick={(e) => {
          const { pixel } = at(e)
          if (pixel >= 0) onPick?.(pixel)
        }}
      />
      {hovered && hp !== undefined && hover && (
        <div
          className="pointer-events-none absolute z-10 max-w-80 rounded-lg bg-slate-950/90 px-3 py-2 text-xs text-slate-300 shadow-xl ring-1 shadow-black/50 ring-slate-700/60 backdrop-blur"
          style={{ left: Math.min(hover.x + 16, width - 320), top: Math.min(hover.y + 16, height - 80) }}
        >
          <div className="font-mono text-slate-50">{hovered.family}</div>
          {hoveredName && hoveredName.length > 0 && (
            <div className="font-mono break-words text-slate-200">
              {hoveredName.map((l, i) => (
                <span key={l.label}>
                  {i > 0 && <span className="text-slate-600"> · </span>}
                  <span className="text-slate-500">{l.label}=</span>
                  {l.value}
                </span>
              ))}
            </div>
          )}
          <div className="text-slate-400">{hovered.entity}</div>
          <div className="mt-0.5">
            <span className="text-slate-500">{hovered.kind}</span> · {stateText(hp)}
            {lit(hp) && (
              <span className="text-amber-300">
                {' '}
                · {heat(hp) >= 1 ? 'three times its bar or more' : `about ${(1 + heat(hp) * 2).toFixed(1)}× its bar`}
              </span>
            )}
          </div>
          <div className="mt-1 text-[10px] text-slate-500">click to put it on trial</div>
        </div>
      )}
    </div>
  )
}
