import { screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { fixtures, mockApi, renderAt } from '../test/render'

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
    const rows = screen.getAllByRole('row').slice(1)
    expect(rows).toHaveLength(4)
    expect(within(rows[0]!).getByText('waiting for triage')).toBeInTheDocument()
    expect(within(rows[1]!).getByText(triaged!.title)).toBeInTheDocument()
    expect(within(rows[1]!).getByText(triaged!.finding!.verdict.verdict)).toBeInTheDocument()
    expect(within(rows[1]!).getByText('2 signals')).toBeInTheDocument()
    expect(within(rows[2]!).getByText('never triaged')).toBeInTheDocument()
    expect(within(rows[0]!).getByRole('link')).toHaveAttribute('href', `/candidates/${waiting!.short_id}`)

    await userEvent.click(screen.getByRole('button', { name: 'Without a finding' }))
    const left = screen.getAllByRole('row').slice(1)
    expect(left).toHaveLength(2)
    expect(within(left[1]!).getByRole('link')).toHaveAttribute('href', `/candidates/${missed!.short_id}`)
  })
})
