import type { Cause, Verdict } from '../api/types'

/** A cause as the model numbered it: the verifier's version when it kept it, the model's with why when it dropped it. */
export interface NumberedCause {
  n: number
  cause: Cause
  /** Why the verifier dropped it; missing when it kept it. */
  dropped?: string
  /** The verifier's other notes on a cause it dropped, such as the citations it added before it gave up on it. */
  notes?: string[]
}

const droppedRE = /^cause (\d+) dropped: (.*)$/
const aboutRE = /^cause (\d+): /

/**
 * Lines up the model's causes with what the verifier kept, so each keeps the number the verifier's notes use, and the
 * dropped ones show where they were. The verifier keeps causes in order and notes each one it drops as "cause N
 * dropped: why". When the two don't add up, as for a finding stored without its answer, only the kept causes are
 * numbered, as they come.
 */
export function numberCauses(
  answer: Verdict | undefined,
  kept: Verdict,
  problems: string[] | undefined,
): NumberedCause[] {
  const keptCauses = kept.causes ?? []
  const asKept = keptCauses.map((cause, i) => ({ n: i + 1, cause }))
  const answered = answer?.causes ?? []
  const dropped = new Map<number, string>()
  for (const p of problems ?? []) {
    const m = droppedRE.exec(p)
    if (m) dropped.set(Number(m[1]), m[2]!)
  }
  if (answered.length !== keptCauses.length + dropped.size) return asKept
  const out: NumberedCause[] = []
  let next = 0
  for (const [i, cause] of answered.entries()) {
    const n = i + 1
    const why = dropped.get(n)
    if (why !== undefined) {
      const notes = (problems ?? []).filter((p) => Number(aboutRE.exec(p)?.[1]) === n)
      out.push(notes.length > 0 ? { n, cause, dropped: why, notes } : { n, cause, dropped: why })
    } else if (next < keptCauses.length) {
      out.push({ n, cause: keptCauses[next++]! })
    } else {
      return asKept
    }
  }
  return out
}

/** The verifier's notes other than those numberCauses shows with the causes it dropped. */
export function otherProblems(problems: string[] | undefined, causes: NumberedCause[]): string[] {
  const shown = new Set(
    causes.flatMap((c) => (c.dropped === undefined ? [] : [`cause ${c.n} dropped: ${c.dropped}`, ...(c.notes ?? [])])),
  )
  return (problems ?? []).filter((p) => !shown.has(p))
}
