import { describe, expect, it } from 'vitest'
import type { WallLayout } from '../api/types'
import { fixtures } from '../test/render'
import {
  applyPixels,
  decodePixels,
  describePixel,
  encodePixels,
  groupLit,
  groupTitle,
  heat,
  jobHue,
  lit,
  pixelAt,
  newSignals,
  pinWithKey,
  pixelHues,
  placeWall,
  scoreRates,
  shelves,
  signalGroup,
  signalNews,
  squarify,
  toggleGroup,
  wallGroups,
  wallStates,
} from './wall'

describe('squarify', () => {
  it('gives each value an area in proportion, inside the rectangle, without overlaps', () => {
    const rect = { x: 0, y: 0, w: 300, h: 200 }
    const values = [500, 300, 120, 60, 20, 0]
    const rs = squarify(values, rect)
    const total = values.reduce((a, b) => a + b, 0)
    rs.forEach((r, i) => {
      expect(r.w * r.h).toBeCloseTo((values[i]! / total) * rect.w * rect.h, 3)
      expect(r.x).toBeGreaterThanOrEqual(-1e-9)
      expect(r.y).toBeGreaterThanOrEqual(-1e-9)
      expect(r.x + r.w).toBeLessThanOrEqual(rect.w + 1e-9)
      expect(r.y + r.h).toBeLessThanOrEqual(rect.h + 1e-9)
    })
    for (let i = 0; i < rs.length; i++)
      for (let j = i + 1; j < rs.length; j++) {
        const a = rs[i]!
        const b = rs[j]!
        const overlap =
          Math.max(0, Math.min(a.x + a.w, b.x + b.w) - Math.max(a.x, b.x)) *
          Math.max(0, Math.min(a.y + a.h, b.y + b.h) - Math.max(a.y, b.y))
        expect(overlap).toBeLessThan(1e-6)
      }
  })
})

const layout: WallLayout = {
  version: 3,
  group_by: 'job',
  entities: ['host=a', 'host=b'],
  groups: [
    {
      name: 'node',
      families: [
        { job: 'node', name: 'cpu', kind: 'rate', entities: [0, 0, 0, 1, 1, 1] },
        { job: 'node', name: 'mem', kind: 'gauge', entities: [0, 1] },
      ],
    },
    { name: 'app', families: [{ job: 'app', name: 'queue', kind: 'gauge', entities: [1] }] },
  ],
  values: [
    { value: 'node', series: 8 },
    { value: 'app', series: 1 },
  ],
  labels: [{ value: 'host', series: 9 }],
}

describe('shelves', () => {
  it('packs families largest first, a big one on rows of its own, small ones side by side a cell apart, none split', () => {
    const cells: Record<number, [number, number][]> = {}
    const rows = shelves([2, 12, 3, 4, 1], 10, (f, _k, row, col) => (cells[f] ??= []).push([row, col]))
    // 12 fills row 0 and two cells of row 1; then 4 (from col 3), 3 (from col 8: 8+3 > 10, so the next row), 2, 1.
    expect(cells[1]![0]).toEqual([0, 0])
    expect(cells[1]![11]).toEqual([1, 1])
    expect(cells[3]!.map(([r, c]) => `${r}:${c}`)).toEqual(['1:3', '1:4', '1:5', '1:6'])
    expect(cells[2]!.map(([r, c]) => `${r}:${c}`)).toEqual(['2:0', '2:1', '2:2'])
    expect(cells[0]!.map(([r, c]) => `${r}:${c}`)).toEqual(['2:4', '2:5'])
    expect(cells[4]).toEqual([[2, 7]])
    expect(rows).toBe(3)
  })

  it('needs far fewer rows than a row a family when most families are small', () => {
    const sizes = [588, 407, 196, 145, ...Array<number>(80).fill(2), ...Array<number>(20).fill(1)]
    const cols = 120
    expect(shelves(sizes, cols)).toBeLessThan(20)
    expect(sizes.reduce((n, k) => n + Math.ceil(k / cols), 0)).toBeGreaterThan(100)
  })
})

describe('placeWall', () => {
  it('puts every pixel in its group block, without overlaps, and finds it again', () => {
    const p = placeWall(layout, 200, 120)
    expect(p.blocks.map((b) => [b.group, b.title, b.first, b.count])).toEqual([
      ['node', 'node', 0, 8],
      ['app', 'app', 8, 1],
    ])
    const node = p.blocks[0]!
    const seen = new Set<string>()
    for (let i = 0; i < 9; i++) {
      const b = i < 8 ? node : p.blocks[1]!
      expect(p.x[i]).toBeGreaterThanOrEqual(b.rect.x)
      expect(p.x[i]! + p.size[i]!).toBeLessThanOrEqual(b.rect.x + b.rect.w + 1e-6)
      expect(p.y[i]! + p.size[i]!).toBeLessThanOrEqual(b.rect.y + b.rect.h + 1e-6)
      expect(pixelAt(p, p.x[i]! + p.size[i]! / 2, p.y[i]! + p.size[i]! / 2)).toBe(i)
      seen.add(`${p.x[i]},${p.y[i]}`)
    }
    expect(seen.size).toBe(9)
    expect(pixelAt(p, -5, -5)).toBe(-1)
  })

  it('gives a group of many small families pixels as big as its area allows', () => {
    const many: WallLayout = {
      ...layout,
      version: 1,
      entities: ['host=a'],
      groups: [
        {
          name: 'synapse',
          families: Array.from({ length: 150 }, (_, i) => ({
            job: 'synapse',
            name: `f${i}`,
            kind: 'gauge',
            entities: [0, 0, 0],
          })),
        },
      ],
    }
    // 450 pixels in 600 × 400: a row a family would allow 2 px; on shelves they're over 10.
    expect(placeWall(many, 600, 400).blocks[0]!.size).toBeGreaterThan(10)
  })

  it('describes a pixel by its group, job, family and entity', () => {
    expect(describePixel(layout, 4)).toEqual({
      group: 'node',
      job: 'node',
      family: 'cpu',
      kind: 'rate',
      entity: 'host=b',
    })
    expect(describePixel(layout, 8)).toEqual({
      group: 'app',
      job: 'app',
      family: 'queue',
      kind: 'gauge',
      entity: 'host=b',
    })
    expect(describePixel(layout, 9)).toBeUndefined()
  })

  it("titles a group by its value, the series without the label as such, and a wall that isn't grouped as one", () => {
    expect(groupTitle('host', 'a.example.com')).toBe('a.example.com')
    expect(groupTitle('host', '')).toBe('(no host)')
    expect(groupTitle('', '')).toBe('every series')
  })

  it("colours each pixel by its job, whichever group it's in", () => {
    const byHost: WallLayout = {
      ...layout,
      group_by: 'host',
      groups: [
        {
          name: 'a',
          families: [
            { job: 'app', name: 'queue', kind: 'gauge', entities: [0] },
            { job: 'node', name: 'cpu', kind: 'rate', entities: [0, 0] },
          ],
        },
      ],
    }
    expect(Array.from(pixelHues(byHost))).toEqual([jobHue('app'), jobHue('node'), jobHue('node')])
  })
})

describe('toggleGroup', () => {
  const values = [
    { value: 'a', series: 5 },
    { value: 'b', series: 3 },
    { value: '', series: 1 },
  ]
  it('takes a group away from every one, adds it back, and is every one again when all are picked', () => {
    expect(toggleGroup(values, undefined, 'b')).toEqual(['a', ''])
    expect(toggleGroup(values, ['a'], '')).toEqual(['a', ''])
    expect(toggleGroup(values, ['a', ''], 'b')).toBeUndefined()
  })
  it("doesn't leave none", () => {
    expect(toggleGroup(values, ['a'], 'a')).toEqual(['a'])
  })
})

describe('pixels', () => {
  it("decodes a frame and reads a pixel's state and heat", () => {
    // As the golden file has it: the first series lit by both bits, at the top of the scale; three calm.
    const px = decodePixels('9gICAg==')
    expect([...px]).toEqual([0xf6, 2, 2, 2])
    expect(lit(px[0]!)).toBe(true)
    expect(px[0]! & 0xf).toBe(wallStates.both)
    expect(heat(px[0]!)).toBe(1)
    expect(lit(px[1]!)).toBe(false)
  })
})

describe('applyPixels', () => {
  const frame = {
    at: '2026-11-25T12:00:00Z',
    layout: 3,
    pixels: encodePixels(new Uint8Array([2, 2, 2, 2])),
    signals: [],
    ticker: { series: 4, models: 8, lit: 0, anomalous: 0, scored: 0 },
  }
  const ticker = { series: 4, models: 8, lit: 1, anomalous: 0, scored: 4 }

  it('changes the pixels named, and takes the time, signals and ticker', () => {
    const next = applyPixels(frame, {
      at: '2026-11-25T12:00:05Z',
      layout: 3,
      changes: [1, 0x34, 3, 1],
      signals: [],
      ticker,
    })
    expect(next && Array.from(decodePixels(next.pixels))).toEqual([2, 0x34, 2, 1])
    expect(next?.at).toBe('2026-11-25T12:00:05Z')
    expect(next?.ticker.lit).toBe(1)
    expect(Array.from(decodePixels(frame.pixels))).toEqual([2, 2, 2, 2])
  })

  it('leaves a frame of another layout to a whole frame', () => {
    expect(applyPixels(frame, { at: frame.at, layout: 4, changes: [0, 1], signals: [], ticker })).toBeUndefined()
  })

  it('round-trips pixels larger than one chunk of the encoder', () => {
    const px = new Uint8Array(70_000).map((_, i) => i % 251)
    expect(Array.from(decodePixels(encodePixels(px)))).toEqual(Array.from(px))
  })
})

describe('wallGroups', () => {
  const layout: WallLayout = {
    version: 1,
    group_by: 'job',
    entities: ['host=a', 'host=b'],
    groups: [
      { name: 'node', families: [{ job: 'node', name: 'cpu', kind: 'rate', entities: [0, 0, 1] }] },
      { name: 'app', families: [{ job: 'app', name: 'cpu', kind: 'rate', entities: [0] }] },
    ],
    values: [],
    labels: [],
  }
  it("names each pixel's family on its entity, a job's apart from another's", () => {
    const g = wallGroups(layout)
    expect(Array.from(g.of)).toEqual([0, 0, 1, 2])
    expect(g.groups[1]).toEqual({ job: 'node', family: 'cpu', entity: 'host=b' })
    expect(signalGroup(g, { group: 'node', job: 'node', family: 'cpu', entity: 'host=a', open: false })).toBe(0)
    expect(signalGroup(g, { group: 'db', job: 'db', family: 'cpu', entity: 'host=a', open: false })).toBe(-1)
    expect(
      groupLit(g, new Uint8Array([wallStates.kmeans, wallStates.calm, wallStates.level, wallStates.level]), 0),
    ).toEqual({
      lit: 1,
      total: 2,
    })
  })

  it('puts a signal that just opened in words, with how many of its series are lit', () => {
    const g = wallGroups(layout)
    const px = new Uint8Array([wallStates.kmeans, wallStates.calm, wallStates.level, wallStates.level])
    const a = { group: 'node', job: 'node', family: 'cpu', entity: 'host=a', open: true }
    const b = { group: 'db', job: 'db', family: 'locks', entity: '', open: false }
    expect(signalNews([a], g, px)).toEqual({ title: 'cpu on host=a', detail: '1 of 2 series unusual', open: true })
    expect(signalNews([b, a, a], g, px)).toEqual({
      title: 'locks',
      detail: 'its series unusual together, and 2 more signals',
      open: false,
    })
    expect(signalNews([], g, px)).toBeUndefined()
  })
})

describe('newSignals', () => {
  const a = { group: 'node', job: 'node', family: 'cpu', entity: 'host=a', open: false }
  const b = { group: 'node', job: 'node', family: 'mem', entity: 'host=a', open: true }
  it('finds the signals that opened since, and none at the first frame', () => {
    expect(newSignals(undefined, [a])).toEqual([])
    expect(newSignals([a], [a, b])).toEqual([b])
    expect(newSignals([a, b], [b])).toEqual([])
  })
})

describe('scoreRates', () => {
  const at = (s: number, scored: number) => ({ t: s * 1000, scored })
  it('counts samples a minute over the last minute, and a sparkline of earlier minutes', () => {
    const samples = [at(0, 0), at(60, 1200), at(120, 3600), at(180, 5400)]
    const { rate, spark } = scoreRates(samples, 180_000, { step: 60_000, span: 120_000 })
    expect(rate).toBeCloseTo(1800)
    expect(spark.map(Math.round)).toEqual([1200, 2400, 1800])
  })
  it('starts again after a restart, when the count falls', () => {
    const { rate } = scoreRates([at(0, 9000), at(60, 9600), at(90, 100), at(150, 700)], 150_000)
    expect(rate).toBeCloseTo(600)
  })
  it("goes by what it has before a minute of counts, once there's a step's worth", () => {
    expect(scoreRates([at(0, 0), at(30, 300)], 30_000).rate).toBeCloseTo(600)
    expect(scoreRates([at(0, 0), at(10, 100)], 10_000).rate).toBeUndefined()
    expect(scoreRates([at(0, 0)], 0).rate).toBeUndefined()
  })
})

describe('pinWithKey', () => {
  const view = { ...fixtures.jury, why: 'pinned' as const, layout: 4, pixel: 9 }
  it('takes the key of the series the jury answered the pin with, so the pin follows it to a new layout', () => {
    expect(pinWithKey({ layout: 4, pixel: 9 }, view, false)).toEqual({ layout: 4, pixel: 9, key: view.key })
  })
  it("adds nothing to a pin with a key, to no pin, or from an answer that isn't to this pin", () => {
    expect(pinWithKey({ layout: 4, pixel: 9, key: 'k' }, view, false)).toBeUndefined()
    expect(pinWithKey(undefined, view, false)).toBeUndefined()
    expect(pinWithKey({ layout: 4, pixel: 9 }, view, true)).toBeUndefined()
    expect(pinWithKey({ layout: 4, pixel: 8 }, view, false)).toBeUndefined()
    expect(pinWithKey({ layout: 4, pixel: 9 }, { ...view, why: 'tour' }, false)).toBeUndefined()
  })
})
