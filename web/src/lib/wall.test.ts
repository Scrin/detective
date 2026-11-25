import { describe, expect, it } from 'vitest'
import type { WallLayout } from '../api/types'
import {
  applyPixels,
  decodePixels,
  describePixel,
  encodePixels,
  heat,
  lit,
  pixelAt,
  placeWall,
  shelves,
  squarify,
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
  entities: ['host=a', 'host=b'],
  jobs: [
    {
      name: 'node',
      families: [
        { name: 'cpu', kind: 'rate', entities: [0, 0, 0, 1, 1, 1] },
        { name: 'mem', kind: 'gauge', entities: [0, 1] },
      ],
    },
    { name: 'app', families: [{ name: 'queue', kind: 'gauge', entities: [1] }] },
  ],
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
  it('puts every pixel in its job block, without overlaps, and finds it again', () => {
    const p = placeWall(layout, 200, 120)
    expect(p.blocks.map((b) => [b.job, b.first, b.count])).toEqual([
      ['node', 0, 8],
      ['app', 8, 1],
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

  it('gives a job of many small families pixels as big as its area allows', () => {
    const many: WallLayout = {
      version: 1,
      entities: ['host=a'],
      jobs: [
        {
          name: 'synapse',
          families: Array.from({ length: 150 }, (_, i) => ({ name: `f${i}`, kind: 'gauge', entities: [0, 0, 0] })),
        },
      ],
    }
    // 450 pixels in 600 × 400: a row a family would allow 2 px; on shelves they're over 10.
    expect(placeWall(many, 600, 400).blocks[0]!.size).toBeGreaterThan(10)
  })

  it('describes a pixel by its job, family and entity', () => {
    expect(describePixel(layout, 4)).toEqual({ job: 'node', family: 'cpu', kind: 'rate', entity: 'host=b' })
    expect(describePixel(layout, 8)).toEqual({ job: 'app', family: 'queue', kind: 'gauge', entity: 'host=b' })
    expect(describePixel(layout, 9)).toBeUndefined()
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
    ticker: { series: 4, models: 8, lit: 0, anomalous: 0 },
  }
  const ticker = { series: 4, models: 8, lit: 1, anomalous: 0 }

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
