import type { JuryPin, JuryView, PixelsEvent, WallFrame, WallLayout, WallSignal, WallValue } from '../api/types'

// The LED wall's geometry and colours, apart from the canvas that draws them, so they can be tested.

export interface Rect {
  x: number
  y: number
  w: number
  h: number
}

/** The wall's pixel states, the low 4 bits of a pixel (metricml's State constants). */
export const wallStates = { warming: 0, constant: 1, calm: 2, stale: 3, kmeans: 4, level: 5, both: 6 } as const

/** Decodes a frame's pixels: one byte a series. */
export function decodePixels(b64: string): Uint8Array {
  const bin = atob(b64)
  const out = new Uint8Array(bin.length)
  for (let i = 0; i < bin.length; i++) out[i] = bin.charCodeAt(i)
  return out
}

/** Encodes pixels as a frame has them, base64. */
export function encodePixels(px: Uint8Array): string {
  let bin = ''
  for (let i = 0; i < px.length; i += 0x8000) bin += String.fromCharCode(...px.subarray(i, i + 0x8000))
  return btoa(bin)
}

/** Applies the stream's changes to frame; undefined when they're of another layout, which only a whole frame mends. */
export function applyPixels(frame: WallFrame, ev: PixelsEvent): WallFrame | undefined {
  if (ev.layout !== frame.layout) return undefined
  const px = decodePixels(frame.pixels)
  for (let i = 0; i + 1 < ev.changes.length; i += 2) {
    const at = ev.changes[i]
    const v = ev.changes[i + 1]
    if (at !== undefined && v !== undefined && at < px.length) px[at] = v
  }
  return { at: ev.at, layout: ev.layout, pixels: encodePixels(px), signals: ev.signals, ticker: ev.ticker }
}

/** Whether a pixel is lit: its newest sample set a bit. */
export const lit = (p: number) => (p & 0xf) >= wallStates.kmeans

/** How far beyond its bar a lit pixel went, 0 (at the bar) to 1 (three times it or more). */
export const heat = (p: number) => (p >> 4) / 15

/** A pixel's state in words, for the tooltip. */
export function stateText(p: number): string {
  switch (p & 0xf) {
    case wallStates.warming:
      return 'warming up: no models yet'
    case wallStates.constant:
      return 'constant lately'
    case wallStates.calm:
      return 'calm'
    case wallStates.stale:
      return 'no sample lately'
    case wallStates.kmeans:
      return 'unusual in shape'
    case wallStates.level:
      return 'unusual in level'
    default:
      return 'unusual in shape and level'
  }
}

/**
 * Lays values out in rect as a squarified treemap: each value gets a rectangle of area in proportion, as close to
 * square as the algorithm finds. The rectangles come back in the values' order; a value of 0 gets an empty one.
 */
export function squarify(values: number[], rect: Rect): Rect[] {
  const out: Rect[] = values.map(() => ({ x: rect.x, y: rect.y, w: 0, h: 0 }))
  const total = values.reduce((a, b) => a + b, 0)
  if (total <= 0 || rect.w <= 0 || rect.h <= 0) return out
  const scale = (rect.w * rect.h) / total
  const order = values
    .map((v, i) => ({ i, a: v * scale }))
    .filter((e) => e.a > 0)
    .sort((a, b) => b.a - a.a)
  const worst = (row: number[], side: number) => {
    const s = row.reduce((a, b) => a + b, 0)
    const hi = Math.max(...row)
    const lo = Math.min(...row)
    return Math.max((side * side * hi) / (s * s), (s * s) / (side * side * lo))
  }
  let r = { ...rect }
  let row: { i: number; a: number }[] = []
  const place = () => {
    const s = row.reduce((a, e) => a + e.a, 0)
    if (r.w >= r.h) {
      const w = s / r.h
      let y = r.y
      for (const e of row) {
        out[e.i] = { x: r.x, y, w, h: e.a / w }
        y += e.a / w
      }
      r = { x: r.x + w, y: r.y, w: r.w - w, h: r.h }
    } else {
      const h = s / r.w
      let x = r.x
      for (const e of row) {
        out[e.i] = { x, y: r.y, w: e.a / h, h }
        x += e.a / h
      }
      r = { x: r.x, y: r.y + h, w: r.w, h: r.h - h }
    }
    row = []
  }
  for (const e of order) {
    const side = Math.min(r.w, r.h)
    const areas = row.map((x) => x.a)
    if (row.length === 0 || worst([...areas, e.a], side) <= worst(areas, side)) {
      row.push(e)
    } else {
      place()
      row.push(e)
    }
  }
  if (row.length > 0) place()
  return out
}

/** A group's block on the wall: its name and title, where it is, its label's height, and its pixels' size, columns
 * and first index. */
export interface Block {
  group: string
  title: string
  rect: Rect
  label: number
  size: number
  cols: number
  first: number
  count: number
}

/** Where every pixel goes: the blocks, and each pixel's top-left corner and size. */
export interface Placement {
  width: number
  height: number
  blocks: Block[]
  x: Float32Array
  y: Float32Array
  size: Uint8Array
}

/** The gap between blocks, and the height of a block's label when it has room for one. */
const blockGap = 6
const labelHeight = 18

/**
 * Shelves packs families of the given sizes on rows of cols: largest first; a family of a row or more starts a row
 * of its own, and one smaller than a row goes on the current row, a cell after the family before, or on the next
 * row when it doesn't fit, so it's never split. It returns how many rows that takes, and with at, each family's
 * cells by their row and column, in the order of sizes.
 */
export function shelves(
  sizes: number[],
  cols: number,
  at?: (family: number, k: number, row: number, col: number) => void,
): number {
  const order = sizes.map((_, i) => i).sort((a, b) => sizes[b]! - sizes[a]! || a - b)
  let row = 0
  let col = 0
  for (const f of order) {
    const n = sizes[f]!
    if (n >= cols) {
      if (col > 0) row++
      for (let k = 0; k < n; k++) at?.(f, k, row + Math.floor(k / cols), k % cols)
      row += Math.floor(n / cols)
      col = n % cols
      continue
    }
    let start = col > 0 ? col + 1 : 0
    if (start + n > cols) {
      row++
      start = 0
    }
    for (let k = 0; k < n; k++) at?.(f, k, row, start + k)
    col = start + n
  }
  return row + (col > 0 ? 1 : 0)
}

/** The wall's value for "not grouped", for a display's group. */
export const noGrouping = '-'

/** A group's title: its value, or what it is when it has none. */
export function groupTitle(groupBy: string, name: string): string {
  if (!groupBy) return 'every series'
  return name === '' ? `(no ${groupBy})` : name
}

/**
 * Places the layout's series on a wall of width × height: groups as a squarified treemap by series count, and in each
 * group's block its families on shelves (see shelves), at the largest pixel size that fits the block. A family never
 * shares a row with another only when it fills a row or more, so a group of many small families still fills its
 * block.
 */
export function placeWall(layout: WallLayout, width: number, height: number): Placement {
  const counts = layout.groups.map((g) => g.families.reduce((n, f) => n + f.entities.length, 0))
  const total = counts.reduce((a, b) => a + b, 0)
  const p: Placement = {
    width,
    height,
    blocks: [],
    x: new Float32Array(total),
    y: new Float32Array(total),
    size: new Uint8Array(total),
  }
  const rects = squarify(counts, { x: 0, y: 0, w: width, h: height })
  // The size the pixels would have if the wall were one block: no block's pixels are bigger.
  const ideal = Math.max(1, Math.floor(Math.sqrt((width * height) / Math.max(total, 1)) - 1))
  let first = 0
  layout.groups.forEach((group, j) => {
    const r = rects[j]!
    // Whole pixels, so the canvas draws them crisp.
    const x = Math.ceil(r.x + blockGap / 2)
    const y = Math.ceil(r.y + blockGap / 2)
    const inner = { x, y, w: Math.floor(r.x + r.w - blockGap / 2) - x, h: Math.floor(r.y + r.h - blockGap / 2) - y }
    const label = inner.h >= 44 && inner.w >= 60 ? labelHeight : 0
    const sizes = group.families.map((f) => f.entities.length)
    const colsAt = (size: number) => Math.max(1, Math.floor(inner.w / size))
    // Each block fills its panel at the largest size that fits, up to half again the wall's size, so a small group
    // doesn't get giant lights.
    let size = Math.min(Math.ceil(ideal * 1.5), 40)
    while (size > 1 && (size > inner.w || shelves(sizes, colsAt(size)) * size > inner.h - label)) size--
    const cols = colsAt(size)
    // Each family's first pixel: the layout keeps a group's series in its families' order.
    const starts: number[] = []
    sizes.reduce((n, k, i) => ((starts[i] = n), n + k), first)
    shelves(sizes, cols, (f, k, row, col) => {
      const i = starts[f]! + k
      p.x[i] = inner.x + col * size
      p.y[i] = inner.y + label + row * size
      p.size[i] = size
    })
    p.blocks.push({
      group: group.name,
      title: groupTitle(layout.group_by, group.name),
      rect: inner,
      label,
      size,
      cols,
      first,
      count: counts[j]!,
    })
    first += counts[j]!
  })
  return p
}

/** The pixel at (x, y) on the wall, or -1 for none. */
export function pixelAt(p: Placement, x: number, y: number): number {
  for (const b of p.blocks) {
    const r = b.rect
    if (x < r.x || x >= r.x + r.w || y < r.y || y >= r.y + r.h) continue
    for (let i = b.first; i < b.first + b.count; i++) {
      const s = p.size[i]!
      if (x >= p.x[i]! && x < p.x[i]! + s && y >= p.y[i]! && y < p.y[i]! + s) return i
    }
    return -1
  }
  return -1
}

/** Where pixel i is in the layout: its group, job, family and entity. */
export function describePixel(
  layout: WallLayout,
  i: number,
): { group: string; job: string; family: string; kind: string; entity: string } | undefined {
  let n = 0
  for (const g of layout.groups) {
    for (const f of g.families) {
      if (i < n + f.entities.length) {
        return {
          group: g.name,
          job: f.job,
          family: f.name,
          kind: f.kind,
          entity: layout.entities[f.entities[i - n]!] ?? '',
        }
      }
      n += f.entities.length
    }
  }
  return undefined
}

export type RGB = [number, number, number]

export const mix = (a: RGB, b: RGB, t: number): RGB => [
  a[0] + (b[0] - a[0]) * t,
  a[1] + (b[1] - a[1]) * t,
  a[2] + (b[2] - a[2]) * t,
]

export const css = (c: RGB, alpha = 1) =>
  `rgb(${Math.round(c[0])} ${Math.round(c[1])} ${Math.round(c[2])}${alpha < 1 ? ` / ${alpha.toFixed(3)}` : ''})`

/** A job's hue for its calm pixels, the same for the same name: in the cool half of the wheel, blue to violet. */
export function jobHue(name: string): number {
  let h = 0
  for (let i = 0; i < name.length; i++) h = (h * 31 + name.charCodeAt(i)) % 997
  return 170 + (h % 110)
}

/** Each pixel's hue: its job's, whichever group it's in. */
export function pixelHues(layout: WallLayout): Uint16Array {
  const out: number[] = []
  for (const g of layout.groups) {
    for (const f of g.families) {
      const hue = jobHue(f.job)
      for (let k = 0; k < f.entities.length; k++) out.push(hue)
    }
  }
  return Uint16Array.from(out)
}

function hsl(h: number, s: number, l: number): RGB {
  const a = s * Math.min(l, 1 - l)
  const f = (n: number) => {
    const k = (n + h / 30) % 12
    return 255 * (l - a * Math.max(-1, Math.min(k - 3, 9 - k, 1)))
  }
  return [f(0), f(8), f(4)]
}

const amber: RGB = [255, 176, 32]
const red: RGB = [255, 64, 48]
const magenta: RGB = [236, 72, 255]
const rose: RGB = [255, 56, 120]
const white: RGB = [255, 250, 235]

/**
 * A pixel's colour when unlit, as a dim LED: calm in its job's hue, warming grey, constant a deeper blue, stale
 * nearly off. jitter, from -1 to 1, varies its brightness a little, as real LEDs do.
 */
export function baseColour(p: number, hue: number, jitter = 0): RGB {
  const j = 1 + jitter * 0.12
  switch (p & 0xf) {
    case wallStates.warming:
      return hsl(220, 0.12, 0.17 * j)
    case wallStates.constant:
      return hsl(225, 0.55, 0.2 * j)
    case wallStates.stale:
      return hsl(220, 0.2, 0.09 * j)
    default:
      return hsl(hue, 0.38, 0.175 * j)
  }
}

/** A lit pixel's colour: k-means amber to red as it goes further beyond its bar, level magenta, both rose. */
export function litColour(p: number): RGB {
  switch (p & 0xf) {
    case wallStates.level:
      return magenta
    case wallStates.both:
      return rose
    default:
      return mix(amber, red, heat(p))
  }
}

/** A glowing pixel's core: its colour, whitened toward the middle of its glow, as a hot LED looks. */
export function coreColour(hot: RGB, glow: number): RGB {
  return mix(hot, white, 0.55 * glow * glow)
}

/** Which family on which entity each pixel is (of, an index into groups), and the groups by name: the series a
 * metricml signal is about, and the jury's series' peers on the wall. */
export interface WallGroups {
  of: Int32Array
  groups: { job: string; family: string; entity: string }[]
}

export function wallGroups(layout: WallLayout): WallGroups {
  const total = layout.groups.reduce((n, j) => n + j.families.reduce((m, f) => m + f.entities.length, 0), 0)
  const of = new Int32Array(total)
  const groups: WallGroups['groups'] = []
  const index = new Map<string, number>()
  let n = 0
  for (const grp of layout.groups) {
    for (const f of grp.families) {
      for (const e of f.entities) {
        const entity = layout.entities[e] ?? ''
        const k = `${f.job}\u0000${f.name}\u0000${entity}`
        let g = index.get(k)
        if (g === undefined) {
          g = groups.length
          index.set(k, g)
          groups.push({ job: f.job, family: f.name, entity })
        }
        of[n++] = g
      }
    }
  }
  return { of, groups }
}

/** How many of a group's series are lit now, and how many there are. */
export function groupLit(g: WallGroups, pixels: Uint8Array, group: number): { lit: number; total: number } {
  let litN = 0
  let total = 0
  for (let i = 0; i < g.of.length; i++) {
    if (g.of[i] !== group) continue
    total++
    if (lit(pixels[i] ?? 0)) litN++
  }
  return { lit: litN, total }
}

/** The group a signal is about: its job, family and entity; -1 when the wall has none such. */
export function signalGroup(g: WallGroups, s: WallSignal): number {
  return g.groups.findIndex((x) => x.job === s.job && x.family === s.family && x.entity === s.entity)
}

const signalKey = (s: WallSignal) => `${s.job}\u0000${s.family}\u0000${s.entity}`

/** The signals in now that weren't in before; none when there was no before, as at the first frame. */
export function newSignals(before: WallSignal[] | undefined, now: WallSignal[]): WallSignal[] {
  if (!before) return []
  const had = new Set(before.map(signalKey))
  return now.filter((s) => !had.has(signalKey(s)))
}

/** A signal that just opened, in words: what it's about, and how many of that family's series on that entity are lit
 * now; open when it opened a candidate of its own. */
export function signalNews(
  fresh: WallSignal[],
  g: WallGroups,
  pixels: Uint8Array,
): { title: string; detail: string; open: boolean } | undefined {
  const s = fresh[0]
  if (!s) return undefined
  const group = signalGroup(g, s)
  const { lit: n, total } = group < 0 ? { lit: 0, total: 0 } : groupLit(g, pixels, group)
  const more = fresh.length - 1
  const detail = [
    total > 0 ? `${n} of ${total} series unusual` : 'its series unusual together',
    more > 0 ? `and ${more} more ${more === 1 ? 'signal' : 'signals'}` : '',
  ]
    .filter(Boolean)
    .join(', ')
  return { title: s.entity ? `${s.family} on ${s.entity}` : s.family, detail, open: s.open }
}

/** Whether a display that shows only these groups (every one when undefined) shows the group. */
export const shows = (only: string[] | undefined, group: string) => only === undefined || only.includes(group)

/** The groups shown after a click on one: it's added or taken away; every group when that makes all of values, which
 * is undefined; and the same when it would leave none, as a wall of nothing isn't a choice. */
export function toggleGroup(values: WallValue[], only: string[] | undefined, group: string): string[] | undefined {
  const all = values.map((v) => v.value)
  const now = only ?? all
  const next = now.includes(group) ? now.filter((v) => v !== group) : [...now, group]
  if (next.length === 0) return only
  return all.every((v) => next.includes(v)) ? undefined : next
}

/** The pin with its series' key, once the jury has answered it pinned on the series at its pixel, so it follows that
 * series when new series lay the wall out again; undefined when there's nothing to add: no pin, a key already, or an
 * answer that isn't to this pin, such as the last pin's, kept on show while this one's comes. */
export function pinWithKey(
  pin: JuryPin | undefined,
  view: JuryView | undefined,
  placeholder: boolean,
): JuryPin | undefined {
  if (!pin || pin.key || !view || placeholder || view.why !== 'pinned') return undefined
  if (view.layout !== pin.layout || view.pixel !== pin.pixel) return undefined
  return { ...pin, key: view.key }
}

/** A count of samples scored at a time, in milliseconds. */
export interface ScoredAt {
  t: number
  scored: number
}

/** The count at t, between the samples either side; undefined outside them. */
function scoredAt(samples: ScoredAt[], t: number): number | undefined {
  for (let i = 1; i < samples.length; i++) {
    const a = samples[i - 1]!
    const b = samples[i]!
    if (t >= a.t && t <= b.t) return a.scored + ((b.scored - a.scored) * (t - a.t)) / (b.t - a.t || 1)
  }
  return undefined
}

/** Samples scored a minute: over the last minute, or over what there is from a step's worth, and over each minute
 * ending every step back to span ago, oldest first, for a sparkline. Counts start again at a restart: only the
 * samples since the last fall count. */
export function scoreRates(
  all: ScoredAt[],
  now: number,
  { window = 60_000, step = 15_000, span = 600_000 } = {},
): { rate?: number; spark: number[] } {
  let from = 0
  for (let i = 1; i < all.length; i++) if (all[i]!.scored < all[i - 1]!.scored) from = i
  const samples = all.slice(from)
  const rateAt = (t: number) => {
    const a = scoredAt(samples, t - window)
    const b = scoredAt(samples, t)
    return a === undefined || b === undefined ? undefined : ((b - a) / window) * 60_000
  }
  const spark: number[] = []
  for (let back = span; back >= 0; back -= step) {
    const r = rateAt(now - back)
    if (r !== undefined) spark.push(r)
  }
  const first = samples[0]
  const last = samples[samples.length - 1]
  let rate = last ? rateAt(Math.min(now, last.t)) : undefined
  if (rate === undefined && first && last && last.t - first.t >= step) {
    rate = ((last.scored - first.scored) / (last.t - first.t)) * 60_000
  }
  return { rate, spark }
}
