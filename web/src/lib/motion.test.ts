import { describe, expect, it } from 'vitest'
import { easeOut, tweenAt } from './motion'

describe('tweenAt', () => {
  it('eases each value from where it was to where it goes, each after its delay', () => {
    const delay = (i: number) => i * 100
    expect(tweenAt([0, 0], [10, 10], 0, 200, delay)).toEqual([0, 0])
    const mid = tweenAt([0, 0], [10, 10], 100, 200, delay)
    expect(mid[0]).toBeCloseTo(10 * easeOut(0.5))
    expect(mid[1]).toBe(0)
    expect(tweenAt([0, 0], [10, 10], 300, 200, delay)).toEqual([10, 10])
  })

  it('starts a value it had none for where it goes', () => {
    expect(tweenAt([1], [5, 7], 0, 200, () => 0)).toEqual([1, 7])
  })
})
