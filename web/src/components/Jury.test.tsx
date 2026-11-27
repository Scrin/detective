import { render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import type { ReactElement } from 'react'
import { MemoryRouter } from 'react-router'
import { describe, expect, it } from 'vitest'
import type { JuryView } from '../api/types'
import { formatCompact } from '../lib/format'
import { fixtures } from '../test/render'
import Jury, { rangeGroups, wordSize } from './Jury'

const inRouter = (ui: ReactElement) => render(<MemoryRouter>{ui}</MemoryRouter>)

describe('Jury', () => {
  it('says a level anomaly is one, with the level count first, not as a shape vote of none', () => {
    const view: JuryView = {
      ...fixtures.jury,
      models: fixtures.jury.models.slice(0, 11),
      anomalous: true,
      verdict: { kmeans: false, level: true, voters: 11, agree: 0, level_agree: 11 },
    }
    inRouter(<Jury view={view} tz="UTC" />)
    const fan = screen.getByRole('img', { name: /models: anomaly/ })
    expect(fan).toHaveAccessibleName('11 of 18 models: anomaly, level: 11/11 out of range, shape: 0/11 past bar')
    expect(screen.getByRole('region', { name: 'Jury' })).toHaveTextContent('unusual by: level')
    expect(screen.getByText('11 models judge this series')).toBeInTheDocument()
  })

  it('names the series by the labels that tell it from the others of its family on its entity', () => {
    inRouter(<Jury view={fixtures.jury} tz="UTC" />)
    expect(screen.getByTitle(/tell this series from the others/)).toHaveTextContent('queue=orders')
    inRouter(<Jury view={{ ...fixtures.jury, key: 'alone', name: undefined }} tz="UTC" />)
    expect(screen.getAllByTitle(/tell this series from the others/)).toHaveLength(1)
  })

  it('explains how it decides, on asking', async () => {
    inRouter(<Jury view={fixtures.jury} tz="UTC" />)
    expect(screen.queryByText(/stays flat is unusual in level/)).not.toBeInTheDocument()
    await userEvent.click(screen.getByRole('button', { name: 'How it decides' }))
    expect(screen.getByText(/stays flat is unusual in level/)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Hide how it decides' })).toHaveAttribute('aria-expanded', 'true')
  })

  it("draws its window against every model's range, with the value now, the trial's start and the ranges in words", () => {
    const view: JuryView = {
      ...fixtures.jury,
      models: [
        // Each with the margin the check allows: half the width, or 2% of the level, whichever is more.
        { ...fixtures.jury.models[0]!, lo: 458e6, hi: 470e6, tol_lo: 448.6e6, tol_hi: 479.4e6 },
        { ...fixtures.jury.models[0]!, lo: 465e6, hi: 550e6, tol_lo: 422.5e6, tol_hi: 592.5e6 },
        { ...fixtures.jury.models[0]!, lo: 747e6, hi: 945e6, tol_lo: 648e6, tol_hi: 1044e6 },
      ],
      values: [
        { t: '2026-11-24T06:00:00Z', x: 747e6 },
        { t: '2026-11-24T08:00:00Z', x: 638e6 },
        { t: '2026-11-24T12:00:00Z', x: 638e6 },
      ],
      since: '2026-11-24T06:19:00Z',
      anomalous: true,
    }
    inRouter(<Jury view={view} tz="UTC" />)
    const chart = screen.getByRole('img', { name: /its values over/ })
    expect(chart).toHaveAccessibleName(`its values over 6 h, 638M now, against 3 usual ranges: 458M–550M, 747M–945M`)
    // Each model's range, and its margin around it, fainter.
    const rects = [...chart.querySelectorAll('rect')]
    expect(rects).toHaveLength(6)
    expect(rects.filter((r) => r.getAttribute('opacity') === '0.035')).toHaveLength(3)
    expect(screen.getByText('638M now')).toBeInTheDocument()
    expect(screen.getByText('on trial')).toBeInTheDocument()
    const caption = screen.getByText(/Usual ranges, each model’s shaded/)
    expect(caption).toHaveTextContent(
      'Usual ranges, each model’s shaded, and lighter around it the margin the check allows: 458M–550M (2 models), 747M–945M (1 model).',
    )
  })

  it('pads its axis, but not below 0 for a series that never goes negative', () => {
    const view: JuryView = {
      ...fixtures.jury,
      models: [{ ...fixtures.jury.models[0]!, lo: 0, hi: 10, tol_lo: -5, tol_hi: 15 }],
      values: [
        { t: '2026-11-24T06:00:00Z', x: 0 },
        { t: '2026-11-24T12:00:00Z', x: 100 },
      ],
    }
    inRouter(<Jury view={view} tz="UTC" />)
    expect(screen.getByText('0')).toBeInTheDocument()
    expect(screen.getByText('108')).toBeInTheDocument()
  })

  it("says what the tape's colours mean, and links the series to its page", () => {
    inRouter(<Jury view={fixtures.jury} tz="UTC" />)
    const legend = screen.getByLabelText("what each column's colour means")
    expect(within(legend).getByText('level')).toBeInTheDocument()
    expect(within(legend).getByText('shape')).toBeInTheDocument()
    expect(screen.getByRole('link', { name: fixtures.jury.family })).toHaveAttribute(
      'href',
      `/metricml/series?key=${encodeURIComponent(fixtures.jury.key)}`,
    )
  })

  it('merges overlapping ranges, counting their models', () => {
    const m = fixtures.jury.models[0]!
    expect(
      rangeGroups([
        { ...m, lo: 5, hi: 9 },
        { ...m, lo: 1, hi: 3 },
        { ...m, lo: 2, hi: 4 },
        { ...m, lo: 4, hi: 4 },
      ]),
    ).toEqual([
      { lo: 1, hi: 4, n: 3 },
      { lo: 5, hi: 9, n: 1 },
    ])
    expect(formatCompact(1234567)).toBe('1.23M')
  })

  it("sizes the hub's word to fit inside it: short words at full size, longer ones smaller", () => {
    expect(wordSize('anomaly')).toBe(22)
    expect(wordSize('calm')).toBe(22)
    // About half an em a letter, within the 104 units the hub leaves it.
    for (const w of ['unusual shape', 'out of range']) {
      expect(wordSize(w)).toBeLessThan(22)
      expect(0.52 * w.length * wordSize(w)).toBeLessThanOrEqual(104)
    }
  })
})
