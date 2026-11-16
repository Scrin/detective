import { screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { fixtures, mockApi, renderAt } from '../test/render'

/** The candidates' rows, without the days' heading rows. */
const candidateRows = () => screen.getAllByRole('row').filter((r) => r.querySelector('td'))

describe('CandidatesPage', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('lists every candidate with its triage, and filters to those without a finding', async () => {
    mockApi()
    renderAt('/candidates')
    const [waiting, triaged, missed] = fixtures.candidates
    const summary = await screen.findByText((_, el) => el?.tagName === 'P' && /^4 in 7 d/.test(el.textContent ?? ''))
    expect(summary).toHaveTextContent('4 in 7 d · 2 without a finding · 1 waiting for triage')
    const rows = candidateRows()
    expect(rows).toHaveLength(4)
    // Grouped by day: the three of 6 Nov, then the earlier one's day.
    expect(screen.getByText('Fri 6 Nov')).toBeInTheDocument()
    // The triage is in its column and, for narrow screens, under the title too: jsdom applies no CSS.
    expect(within(rows[0]!).getAllByText('waiting for triage')[0]).toBeInTheDocument()
    expect(within(rows[1]!).getByText(triaged!.title)).toBeInTheDocument()
    expect(within(rows[1]!).getAllByText(triaged!.finding!.verdict.verdict)[0]).toBeInTheDocument()
    expect(within(rows[1]!).getByText('2 signals')).toBeInTheDocument()
    expect(within(rows[2]!).getAllByText('never triaged')[0]).toBeInTheDocument()
    expect(within(rows[0]!).getByRole('link')).toHaveAttribute('href', `/candidates/${waiting!.short_id}`)

    await userEvent.click(screen.getByRole('button', { name: 'Without a finding' }))
    const left = candidateRows()
    expect(left).toHaveLength(2)
    expect(within(left[1]!).getByRole('link')).toHaveAttribute('href', `/candidates/${missed!.short_id}`)
  })

  it('filters by detector, in the URL', async () => {
    mockApi()
    renderAt('/candidates')
    await screen.findByText('Fri 6 Nov')
    await userEvent.selectOptions(screen.getByRole('combobox', { name: 'Detector' }), 'template')
    const rows = candidateRows()
    // The finding's candidate and the earlier one have a template signal.
    expect(rows).toHaveLength(2)
    expect(within(rows[0]!).getByText('shift, template')).toBeInTheDocument()
  })
})
