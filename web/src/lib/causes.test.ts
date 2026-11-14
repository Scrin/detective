import { describe, expect, it } from 'vitest'
import type { Cause, Verdict } from '../api/types'
import { numberCauses, otherProblems } from './causes'

const cause = (text: string, evidence: string[] = ['E1']): Cause => ({ text, evidence, quotes: null })
const verdict = (causes: Cause[]): Verdict => ({
  verdict: 'anomaly',
  severity: 'warning',
  confidence: 'medium',
  title: 't',
  summary: 's',
  causes,
  next_checks: null,
})

describe('numberCauses', () => {
  it('keeps the model’s numbers, with the dropped causes in their places', () => {
    const answer = verdict([cause('one'), cause('two'), cause('three'), cause('four')])
    // The verifier kept the first and third, adding a citation to the third, and dropped the second and fourth, after
    // adding a citation to the second.
    const kept = verdict([cause('one'), cause('three', ['E1', 'E5'])])
    const problems = [
      'cause 2: its number 4.3 is in E15, which it didn’t cite; added',
      'cause 2 dropped: the number 95 isn’t in E1, E15',
      'cause 3: its number 12 is in E5, which it didn’t cite; added',
      'cause 4 dropped: it cites no evidence',
      'severity critical lowered to warning: no signal justifies critical on its own',
    ]
    const got = numberCauses(answer, kept, problems)
    expect(got).toEqual([
      { n: 1, cause: cause('one') },
      {
        n: 2,
        cause: cause('two'),
        dropped: 'the number 95 isn’t in E1, E15',
        notes: ['cause 2: its number 4.3 is in E15, which it didn’t cite; added'],
      },
      { n: 3, cause: cause('three', ['E1', 'E5']) },
      { n: 4, cause: cause('four'), dropped: 'it cites no evidence' },
    ])
    // What's shown with the dropped causes isn't repeated; the rest is.
    expect(otherProblems(problems, got)).toEqual([
      'cause 3: its number 12 is in E5, which it didn’t cite; added',
      'severity critical lowered to warning: no signal justifies critical on its own',
    ])
  })

  it('shows the dropped causes when the verifier kept none', () => {
    const got = numberCauses(verdict([cause('one')]), verdict([]), [
      'cause 1 dropped: it cites E9, which doesn’t exist',
    ])
    expect(got).toEqual([{ n: 1, cause: cause('one'), dropped: 'it cites E9, which doesn’t exist' }])
  })

  it('numbers only the kept causes when the answer doesn’t add up with them', () => {
    const kept = verdict([cause('one'), cause('two')])
    expect(numberCauses(undefined, kept, ['cause 3 dropped: why'])).toEqual([
      { n: 1, cause: cause('one') },
      { n: 2, cause: cause('two') },
    ])
    // The answer is the verdict itself, as on findings that kept everything.
    expect(numberCauses(kept, kept, undefined)).toEqual([
      { n: 1, cause: cause('one') },
      { n: 2, cause: cause('two') },
    ])
  })
})
