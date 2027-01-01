import type { Candidate } from '../api/types'
import { formatFull } from '../lib/format'
import { Panel } from './ui'

/** What the trial rule for ordinary bursts would do with a candidate; nothing for one it isn't about. */
export function OrdinaryBurst({ candidate, tz }: { candidate?: Candidate; tz: string }) {
  const mark = candidate?.ordinary
  if (!mark) return null
  let would = 'The rule would leave this to triage.'
  if (mark.held) {
    would = candidate.end
      ? 'The rule would have held this back: it would never have been judged.'
      : 'The rule would hold this back from triage so far.'
  } else if (mark.released) {
    would = `The rule would have held this back at first, and triaged it from ${formatFull(mark.released, tz)}.`
  }
  return (
    <Panel title="Ordinary burst?" aside={<span className="text-xs text-zinc-500">on trial</span>}>
      <p className="text-zinc-300">{would}</p>
      <p className="mt-1 text-xs break-words text-zinc-400">{mark.why}</p>
    </Panel>
  )
}
