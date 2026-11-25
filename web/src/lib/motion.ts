import { useEffect, useRef, useState } from 'react'

// Motion for the live displays: short, eased, and none where the viewer's system asks for reduced motion. Values
// tween from what was shown to what's new; nothing loops but the wall's lights.

/** Ease out, cubic: fast at first, settling gently. */
export const easeOut = (t: number) => 1 - Math.pow(1 - Math.min(1, Math.max(0, t)), 3)

/** Ease in and out, cubic. */
export const easeInOut = (t: number) => {
  const x = Math.min(1, Math.max(0, t))
  return x < 0.5 ? 4 * x * x * x : 1 - Math.pow(-2 * x + 2, 3) / 2
}

/** Whether the viewer's system asks for reduced motion; false where it can't say, as in tests. */
export function prefersReducedMotion(): boolean {
  return typeof window !== 'undefined' && typeof window.matchMedia === 'function'
    ? window.matchMedia('(prefers-reduced-motion: reduce)').matches
    : false
}

/** Whether the viewer's system asks for reduced motion, following changes. */
export function useReducedMotion(): boolean {
  const [reduce, setReduce] = useState(prefersReducedMotion)
  useEffect(() => {
    if (typeof window.matchMedia !== 'function') return
    const q = window.matchMedia('(prefers-reduced-motion: reduce)')
    const on = () => setReduce(q.matches)
    q.addEventListener('change', on)
    return () => q.removeEventListener('change', on)
  }, [])
  return reduce
}

/** The values at elapsed milliseconds into a tween from from to to: each one starts after its delay and takes ms. */
export function tweenAt(
  from: number[],
  to: number[],
  elapsed: number,
  ms: number,
  delay: (i: number) => number,
): number[] {
  return to.map((v, i) => {
    const f = from[i] ?? v
    return f + (v - f) * easeOut((elapsed - delay(i)) / ms)
  })
}

export interface TweenOptions {
  /** How long each value takes, in milliseconds. */
  ms?: number
  /** A key that, when it changes, starts the values afresh from start rather than from what was shown. */
  restart?: unknown
  /** What a fresh start tweens from, each value; 0 when unset. */
  start?: (i: number) => number
  /** How long each value waits before it moves, in milliseconds, for a cascade. */
  delay?: (i: number) => number
}

/** Values that tween to target whenever it changes, eased; at once with reduced motion, or where there are no
 * animation frames. A change of restart starts them afresh, from the first frame drawn. */
export function useTween(target: number[], { ms = 450, restart, start, delay = () => 0 }: TweenOptions = {}): number[] {
  const reduce = useReducedMotion()
  const still = reduce || typeof requestAnimationFrame !== 'function'
  const [shown, setShown] = useState(target)
  const [seen, setSeen] = useState(restart)
  if (restart !== seen) {
    // A fresh start shows from the first frame, not after the first tick.
    setSeen(restart)
    setShown(target.map((_, i) => start?.(i) ?? 0))
  }
  const shownRef = useRef(target)
  const restarted = useRef(restart)
  const key = target.join(',')
  useEffect(() => {
    const fresh = restart !== restarted.current
    restarted.current = restart
    const to = key === '' ? [] : key.split(',').map(Number)
    if (still) {
      shownRef.current = to
      return
    }
    const from = fresh ? to.map((_, i) => start?.(i) ?? 0) : shownRef.current
    const longest = to.reduce((m, _, i) => Math.max(m, delay(i)), 0) + ms
    const began = performance.now()
    let raf = 0
    const tick = (now: number) => {
      const v = tweenAt(from, to, now - began, ms, delay)
      shownRef.current = v
      setShown(v)
      if (now - began < longest) raf = requestAnimationFrame(tick)
    }
    raf = requestAnimationFrame(tick)
    return () => cancelAnimationFrame(raf)
    // The target is compared by its values (key); the functions are taken as they were at the change.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [key, restart, still, ms])
  return still ? target : target.map((v, i) => shown[i] ?? v)
}

/** A number that counts to its new value, for a ticker. */
export function useCountUp(value: number, ms = 700): number {
  return Math.round(useTween([value], { ms })[0] ?? value)
}
