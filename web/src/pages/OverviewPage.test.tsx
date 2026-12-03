import { screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { fixtures, mockApi, renderAt } from '../test/render'

// The fixture is the API's overview of the last 7 days over its test store: four candidates, two findings, one of
// them anomalous and would notify, without feedback; the other marked noise; the same problem found twice.
describe('OverviewPage', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('shows what was found and how well it was judged, for 30 days unless the URL says otherwise', async () => {
    const calls = mockApi()
    renderAt('/overview')
    const tile = (label: string) => screen.getByRole('region', { name: label })
    expect(within(await screen.findByRole('region', { name: 'Candidates' })).getByText('4')).toBeInTheDocument()
    // 1 in the 3.6 days since the first candidate's day.
    expect(within(tile('Would notify, a day')).getByText('0.3')).toBeInTheDocument()
    expect(within(tile('Useful, of those that would notify')).getByText('—')).toBeInTheDocument()
    expect(within(tile('Waiting for review')).getByRole('link', { name: /Review those/ })).toHaveAttribute(
      'href',
      '/?notify=1&range=30d',
    )
    expect(within(tile('Time to a verdict')).getByText('3 min')).toBeInTheDocument()
    expect(calls.some((c) => c.url === '/api/overview?since=720h')).toBe(true)
    // The problem found twice links to its latest finding, its title shown as text.
    const problem = screen.getByRole('link', { name: 'checkout p95 at about 1 s since the 1.42.0 deploy' })
    expect(problem).toHaveAttribute('href', '/findings/868c954e')
    // What triage cost: a triage's, and this month's with where it's heading.
    expect(screen.getByText('Cost a triage').nextElementSibling).toHaveTextContent('0.00076 EUR median')
    expect(screen.getByText('Triage this month').nextElementSibling).toHaveTextContent(
      "0.00076 EUR so far; 0.02 EUR for the month at the last week's rate",
    )
    // Nothing that only fits one team's targets.
    expect(screen.queryByText(/D5|M3|shadow run|not met/)).not.toBeInTheDocument()
  })

  it('asks for the period and prompt version chosen, in the URL', async () => {
    const calls = mockApi()
    renderAt('/overview')
    await userEvent.click(await screen.findByRole('button', { name: '7 d' }))
    expect(calls.some((c) => c.url === '/api/overview?since=168h')).toBe(true)
    await userEvent.click(screen.getByRole('button', { name: 'All time' }))
    expect(calls.some((c) => c.url === '/api/overview')).toBe(true)
    await userEvent.selectOptions(screen.getByRole('combobox', { name: 'Prompt version' }), 'triage/2')
    expect(calls.some((c) => c.url === '/api/overview?prompt=triage%2F2')).toBe(true)
  })

  it('says what the learned models added, by the part their signals played, only when there is something to say', async () => {
    const involvement = (candidates: number, useful: number, noise: number) => ({
      candidates,
      findings: candidates,
      anomalies: useful,
      would_notify: useful,
      feedback: { useful, noise, 'wrong-cause': 0, none: candidates - useful - noise },
    })
    mockApi({
      overview: {
        ...fixtures.overview,
        metricml: {
          alone: involvement(3, 2, 1),
          led: involvement(1, 0, 0),
          joined: involvement(12, 4, 2),
          without: involvement(40, 10, 20),
          signals: 30,
          promoted: 5,
        },
      },
    })
    const { unmount } = renderAt('/overview')
    const panel = (await screen.findByText('What the learned models added')).closest('section')!
    const alone = within(panel).getByText('opened alone').closest('tr')!
    expect(within(alone).getByText('67%')).toBeInTheDocument()
    expect(within(panel).getByText(/30 of their signals took part, 5 of them promoted/)).toBeInTheDocument()
    unmount()
    mockApi()
    renderAt('/overview')
    await screen.findByText('Problems found again and again')
    expect(screen.queryByText('What the learned models added')).not.toBeInTheDocument()
  })

  it('reads a start date from the URL', async () => {
    const calls = mockApi()
    renderAt('/overview?since=2026-11-01')
    await screen.findByText(/What Detective found/)
    expect(calls.some((c) => c.url === '/api/overview?from=2026-11-01')).toBe(true)
  })
})
