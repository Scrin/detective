import { describe, expect, it } from 'vitest'
import type { WallLayout } from '../api/types'
import { decodePixels, describePixel, heat, lit, pixelAt, placeWall, squarify, wallStates } from './wall'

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

describe('placeWall', () => {
  it('puts every pixel in its job block, each family on rows of its own, and finds it again', () => {
    const p = placeWall(layout, 200, 120)
    expect(p.blocks.map((b) => [b.job, b.first, b.count])).toEqual([
      ['node', 0, 8],
      ['app', 8, 1],
    ])
    const node = p.blocks[0]!
    // The second family starts a row below the first's last.
    expect(p.y[6]).toBeGreaterThan(p.y[5]!)
    expect(p.x[6]).toBe(node.rect.x)
    for (let i = 0; i < 9; i++) {
      const b = i < 8 ? node : p.blocks[1]!
      expect(p.x[i]).toBeGreaterThanOrEqual(b.rect.x)
      expect(p.y[i]! + p.size[i]!).toBeLessThanOrEqual(b.rect.y + b.rect.h + 1e-6)
      expect(pixelAt(p, p.x[i]! + p.size[i]! / 2, p.y[i]! + p.size[i]! / 2)).toBe(i)
    }
    expect(pixelAt(p, -5, -5)).toBe(-1)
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
