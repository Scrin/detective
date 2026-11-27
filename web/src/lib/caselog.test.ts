import { describe, expect, it } from 'vitest'
import type { JuryView } from '../api/types'
import { fixtures } from '../test/render'
import { logPick } from './caselog'

const view = (key: string, why: JuryView['why'] = 'newest'): JuryView => ({ ...fixtures.jury, key, why })

describe('logPick', () => {
  it("logs the autopilot's picks newest first, once each, up to the most it keeps", () => {
    let log = logPick([], view('a'))
    expect(log.map((p) => p.key)).toEqual(['a'])
    expect(logPick(log, view('a'))).toBe(log)
    log = logPick(log, view('b', 'tour'))
    log = logPick(log, view('a', 'hottest'))
    expect(log.map((p) => [p.key, p.why])).toEqual([
      ['a', 'hottest'],
      ['b', 'tour'],
    ])
    for (const k of ['c', 'd', 'e', 'f', 'g']) log = logPick(log, view(k), 4)
    expect(log.map((p) => p.key)).toEqual(['g', 'f', 'e', 'd'])
  })

  it("leaves out pinned series, which aren't the autopilot's", () => {
    const log = logPick([], view('a'))
    expect(logPick(log, view('b', 'pinned'))).toBe(log)
  })

  it("keeps the series' name in a word, when its family has others on its entity", () => {
    expect(logPick([], view('a'))[0]!.name).toBe('orders')
    expect(logPick([], { ...view('a'), name: undefined })[0]!.name).toBeUndefined()
  })

  it('says what the jury found', () => {
    const v = { ...view('a'), verdict: { ...fixtures.jury.verdict, kmeans: false, level: true } }
    expect(logPick([], v)[0]!.found).toBe('level')
  })
})
