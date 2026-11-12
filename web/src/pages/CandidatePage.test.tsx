import { screen } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { fixtures, mockApi, renderAt } from '../test/render'

describe('CandidatePage', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('shows the signals with their links, and links the finding', async () => {
    mockApi()
    const d = fixtures.candidate
    renderAt(`/candidates/${d.short_id}`)
    expect(await screen.findByRole('heading', { name: d.candidate.title })).toBeInTheDocument()
    expect(screen.getByText(d.candidate.signals[0]!.summary)).toBeInTheDocument()
    expect(screen.getByRole('link', { name: 'Query in Grafana' })).toHaveAttribute('href', d.links!.signals[0]![0]!.url)
    expect(screen.getByRole('link', { name: 'Trace in Grafana' })).toHaveAttribute('href', d.links!.trace)
    expect(screen.getByRole('link', { name: /Open the finding/ })).toHaveAttribute('href', `/findings/${d.short_id}`)
    expect(screen.getByText(d.candidate.changes![0]!.detail)).toBeInTheDocument()
  })

  it('says why a candidate has no finding', async () => {
    const d = fixtures.candidate
    mockApi({ candidate: { ...d, triage: 'waiting', finding: undefined, links: { signals: d.links!.signals } } })
    renderAt(`/candidates/${d.short_id}`)
    expect(await screen.findByText(/Not triaged yet/)).toBeInTheDocument()
    expect(screen.queryByRole('link', { name: /Open the finding/ })).not.toBeInTheDocument()
  })

  it('links from a finding to its candidate', async () => {
    mockApi()
    renderAt(`/findings/${fixtures.detail.finding.short_id}`)
    expect(await screen.findByRole('link', { name: 'What detection found' })).toHaveAttribute(
      'href',
      `/candidates/${fixtures.detail.finding.short_id}`,
    )
  })
})
