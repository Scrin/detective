import { screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { fixtures, mockApi, renderAt } from '../test/render'

describe('FindingsPage', () => {
  beforeEach(() => {
    mockApi()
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
    const row = screen.getByText(open!.verdict.title).closest('tr')!
    expect(within(row).getByText('would notify')).toBeInTheDocument()
    expect(within(row).getByText('warning')).toBeInTheDocument()

    await userEvent.click(screen.getByRole('button', { name: 'Unreviewed only' }))
    const other = (await screen.findByText(reviewed!.verdict.title)).closest('tr')!
    expect(within(other).getByText('Noise')).toBeInTheDocument()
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
