import type { JuryView } from '../api/types'
import { shortName } from './names'
import { decided } from './verdict'

// The showcase's case log: the series the autopilot has put before the jury, newest first, kept in the browser for
// as long as the page is open. Pinned series aren't the autopilot's picks, so they aren't logged.

/** One of the autopilot's picks: the series, where it is on the wall, why it was picked and what the jury found. */
export interface Pick {
  key: string
  layout: number
  pixel: number
  family: string
  /** The series' name in a word, when its family has others on its entity. */
  name?: string
  entity: string
  why: Exclude<JuryView['why'], 'pinned'>
  at: string
  found: ReturnType<typeof decided>
}

/** The log with view's series first when the autopilot has just picked it; the same log, not a copy, otherwise. */
export function logPick(log: Pick[], view: JuryView, max = 6): Pick[] {
  if (view.why === 'pinned' || log[0]?.key === view.key) return log
  const pick: Pick = {
    key: view.key,
    layout: view.layout,
    pixel: view.pixel,
    family: view.family,
    name: shortName(view.name),
    entity: view.entity,
    why: view.why,
    at: view.at,
    found: decided(view.verdict),
  }
  return [pick, ...log.filter((p) => p.key !== view.key)].slice(0, max)
}

/** Why the autopilot picked a series, in a word or two. */
export const pickedFor: Record<Pick['why'], string> = {
  newest: 'newly lit',
  hottest: 'hottest',
  tour: 'touring',
}
