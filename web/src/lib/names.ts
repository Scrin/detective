import type { NameLabel } from '../api/types'

// A series' name: the labels that tell it from the other series of its family on its entity, such as a sensor's
// name. They're data from the stack, shown as text only.

/** The name as one line: "name=Freezer · mac=F48A9E7D8181"; empty without one. */
export function nameText(name?: NameLabel[]): string {
  return (name ?? []).map((l) => `${l.label}=${l.value}`).join(' · ')
}

/** The name in a word, for a caption: its first label's value, cut short when long; undefined without one. */
export function shortName(name?: NameLabel[], max = 32): string | undefined {
  const v = name?.[0]?.value
  if (!v) return undefined
  return v.length > max ? `${v.slice(0, max - 1)}…` : v
}
