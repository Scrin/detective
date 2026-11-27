import { describe, expect, it } from 'vitest'
import { nameText, shortName } from './names'

describe('series names', () => {
  const name = [
    { label: 'name', value: 'Freezer' },
    { label: 'mac', value: 'F48A9E7D8181' },
  ]

  it('writes every label on one line', () => {
    expect(nameText(name)).toBe('name=Freezer · mac=F48A9E7D8181')
    expect(nameText(undefined)).toBe('')
  })

  it('shortens to the first value, cut when long', () => {
    expect(shortName(name)).toBe('Freezer')
    expect(shortName([{ label: 'friendly_name', value: 'x'.repeat(40) }], 10)).toBe(`${'x'.repeat(9)}…`)
    expect(shortName([])).toBeUndefined()
  })
})
