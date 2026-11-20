// The two checks a series' models make on a sample, in words: shape, how the series moves against the patterns the
// models learned, and level, its value against the ranges they saw. A sample is unusual when every model finds it
// so by either check; the words always name both, so a level anomaly doesn't read as a shape vote of none.

export interface Verdict {
  kmeans: boolean
  level: boolean
  voters: number
  agree: number
  level_agree: number
}

/** Which checks found the sample unusual: shape, level, shape and level, or none. */
export function decided(v: Verdict): 'shape and level' | 'shape' | 'level' | 'calm' {
  return v.kmeans && v.level ? 'shape and level' : v.kmeans ? 'shape' : v.level ? 'level' : 'calm'
}

/** The shape check's count: models past their bar, of those that vote. */
export function shapeCount(v: Verdict): string {
  return v.voters === 0 ? 'no model votes yet' : `${v.agree} of ${v.voters} past their bar`
}

/** The level check's count: models whose range the value is outside of; until the models cover a day, none. */
export function levelCount(v: Verdict, models: number, levelOn: boolean): string {
  return levelOn ? `outside ${v.level_agree} of ${models} ranges` : 'checked once the models cover a day'
}

/** Whether models trained from..to cover a day, so the level check counts. */
export function coversDay(models: { from: string; to: string }[]): boolean {
  if (models.length === 0) return false
  return Date.parse(models[models.length - 1]!.to) - Date.parse(models[0]!.from) >= 24 * 3_600_000
}
