import { screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { fixtures, mockApi, renderAt } from '../test/render'

describe('FindingsPage', () => {
  beforeEach(() => {
    mockApi()
  })

  it('groups the findings by day, and filters by detector and signal', async () => {
    const [open, reviewed] = fixtures.findings
    renderAt('/?all=1')
    expect(await screen.findByText(open!.verdict.title)).toBeInTheDocument()
    const header = screen.getByText('Fri 6 Nov').closest('th')!
    expect(header).toHaveTextContent('Fri 6 Nov · 1 finding · 1 anomaly · 1 would notify')
    await userEvent.selectOptions(screen.getByRole('combobox', { name: 'Any detector' }), 'template')
    expect(screen.getByText(open!.verdict.title)).toBeInTheDocument()
    await userEvent.selectOptions(screen.getByRole('combobox', { name: 'Any signal' }), 'span_latency')
    // The earlier finding's candidate has the same signals, so both stay.
    expect(screen.getByText(reviewed!.verdict.title)).toBeInTheDocument()
  })

  it('shows 200 findings, and more on request', async () => {
    vi.unstubAllGlobals()
    const many = Array.from({ length: 205 }, (_, i) => ({
      ...fixtures.findings[0]!,
      id: `f@${i}`,
      short_id: `f${i}`,
      verdict: { ...fixtures.findings[0]!.verdict, title: `finding ${i}` },
    }))
    mockApi({ findings: many })
    renderAt('/')
    expect(await screen.findByText('finding 199')).toBeInTheDocument()
    expect(screen.queryByText('finding 200')).not.toBeInTheDocument()
    await userEvent.click(screen.getByRole('button', { name: 'Show 5 more of the 5 left' }))
    expect(screen.getByText('finding 204')).toBeInTheDocument()
  })

  it('says why the list is empty: here, no LLM to judge candidates', async () => {
    vi.unstubAllGlobals()
    mockApi({ findings: [], settings: { ...fixtures.settings, triage: false } })
    renderAt('/')
    const why = await screen.findByText(/candidates aren’t triaged/)
    expect(within(why).getByRole('link', { name: 'Candidates' })).toHaveAttribute('href', '/candidates')
  })
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('lists unreviewed findings first, and the reviewed ones on request', async () => {
    const [open, reviewed] = fixtures.findings
    renderAt('/')
    expect(await screen.findByText(open!.verdict.title)).toBeInTheDocument()
    expect(screen.queryByText(reviewed!.verdict.title)).not.toBeInTheDocument()
    expect(screen.getByText('1 unreviewed')).toBeInTheDocument()
    // Badges are in their columns and, for narrow screens, under the title too: jsdom applies no CSS, so both are here.
    const row = screen.getByText(open!.verdict.title).closest('tr')!
    expect(within(row).getAllByText('would notify')[0]).toBeInTheDocument()
    expect(within(row).getAllByText('warning')[0]).toBeInTheDocument()

    await userEvent.click(screen.getByRole('button', { name: 'Unreviewed only' }))
    const other = (await screen.findByText(reviewed!.verdict.title)).closest('tr')!
    expect(within(other).getAllByText('Noise')[0]).toBeInTheDocument()
  })

  it('shows only the findings that would notify, on request', async () => {
    renderAt('/?all=1&notify=1')
    expect(await screen.findByText(fixtures.findings[0]!.verdict.title)).toBeInTheDocument()
    expect(screen.queryByText(fixtures.findings[1]!.verdict.title)).not.toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Would notify' })).toHaveAttribute('aria-pressed', 'true')
  })

  it('searches titles and entities', async () => {
    renderAt('/?all=1&q=nightly')
    expect(await screen.findByText(fixtures.findings[1]!.verdict.title)).toBeInTheDocument()
    expect(screen.queryByText(fixtures.findings[0]!.verdict.title)).not.toBeInTheDocument()
  })
})
