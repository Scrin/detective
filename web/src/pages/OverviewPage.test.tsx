import { screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mockApi, renderAt } from '../test/render'

describe('OverviewPage', () => {
  beforeEach(() => {
    vi.useFakeTimers({ toFake: ['Date'] })
    vi.setSystemTime(new Date('2026-11-07T10:00:00Z'))
  })
  afterEach(() => {
    vi.useRealTimers()
    vi.unstubAllGlobals()
  })

  // The fixtures: an anomaly that would notify, without feedback, and an expected finding marked noise.
  it("shows D5's numbers and what's left to review", async () => {
    mockApi()
    renderAt('/overview')
    const review = (await screen.findByText('Still to review')).closest('section')!
    expect(within(review).getByText('1')).toBeInTheDocument()
    expect(within(review).getByRole('link', { name: /Review the findings/ })).toHaveAttribute(
      'href',
      '/?notify=1&range=30d',
    )
    const useful = screen.getByText('Useful, of those that would notify').closest('section')!
    expect(within(useful).getByText('—')).toBeInTheDocument()
    expect(within(useful).getByText('0 of 0 reviewed')).toBeInTheDocument()
    const perDay = screen.getAllByText('Would notify, a day', { selector: 'h2' })[0]!.closest('section')!
    // 1 in the 5 days from 3 Nov, Helsinki time.
    expect(within(perDay).getByText('0.2')).toBeInTheDocument()
    expect(within(perDay).getByText(': met')).toBeInTheDocument()
    expect(screen.getByRole('meter', { name: '1 of 50 labelled' })).toBeInTheDocument()
  })

  it('narrows to a prompt version, in the URL', async () => {
    mockApi()
    renderAt('/overview')
    await userEvent.selectOptions(await screen.findByRole('combobox', { name: 'Prompt version' }), 'triage/2')
    expect(await screen.findByText(/^1 finding from/)).toBeInTheDocument()
    const days = screen.getAllByRole('img', { name: /Fri 6 Nov/ })
    expect(days[0]).toHaveAccessibleName('Fri 6 Nov: 1 would notify')
  })
})
