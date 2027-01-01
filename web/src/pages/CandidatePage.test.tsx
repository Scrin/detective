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

  it('marks a signal that only joins as evidence, and lists its series', async () => {
    const d = fixtures.candidate
    const [first, ...rest] = d.candidate.signals
    const evidence = {
      ...first!,
      id: 'metricml/queue_depth/host=h1',
      detector: 'metricml',
      summary: 'learned',
      join_only: true,
      series: [
        {
          key: 'queue_depth,host=h1',
          query: 'queue_depth{host="h1"}',
          values: [150, 160, 155, 480, 512],
          kind: 'gauge',
          shape: true,
          level: true,
          value: 512,
          lo: 120,
          hi: 300,
          since: first!.start,
        },
      ],
    }
    mockApi({ candidate: { ...d, candidate: { ...d.candidate, signals: [first!, ...rest, evidence] } } })
    renderAt(`/candidates/${d.short_id}`)
    expect(await screen.findByText('learned')).toBeInTheDocument()
    expect(screen.getAllByText('evidence only')).toHaveLength(1)
    // Its series, each with which check found it unusual and its usual range, linking to its page, with its newest
    // values against that range.
    const query = screen.getByRole('link', { name: 'queue_depth{host="h1"}' })
    expect(query).toHaveAttribute('href', '/metricml/series?key=queue_depth%2Chost%3Dh1')
    expect(screen.getByText(/shape and level · now/)).toBeInTheDocument()
    expect(query.closest('li')!.querySelector('svg path')).not.toBeNull()
  })

  it('names the suppression rule holding a candidate back, and why', async () => {
    const d = fixtures.candidate
    const rule = { rule: 'media-noise', action: 'skip_triage' as const, reason: 'harmless fetches of remote media' }
    mockApi({
      candidate: {
        ...d,
        triage: 'suppressed',
        finding: undefined,
        candidate: { ...d.candidate, suppressed: rule },
      },
    })
    renderAt(`/candidates/${d.short_id}`)
    // On the triage mark and in the triage panel.
    expect(await screen.findAllByText('media-noise')).toHaveLength(2)
    expect(screen.getByText(/keeps it from triage/)).toBeInTheDocument()
    expect(screen.getByText('harmless fetches of remote media')).toBeInTheDocument()
    expect(screen.getByText(/If a signal no rule matches joins it/)).toBeInTheDocument()
  })

  it('says a sealed candidate takes no new signals', async () => {
    const d = fixtures.candidate
    mockApi({ candidate: { ...d, candidate: { ...d.candidate, sealed: true } } })
    renderAt(`/candidates/${d.short_id}`)
    expect(await screen.findByText(/Sealed: its finding has had all the judgements it gets/)).toBeInTheDocument()
  })

  it('says what the trial rule for ordinary bursts would do, and nothing without it', async () => {
    const d = fixtures.candidate
    const ordinary = { from: d.candidate.start, held: true, why: 'span_latency went as far on 5 of the 7 days before.' }
    mockApi({ candidate: { ...d, candidate: { ...d.candidate, end: d.candidate.last_active, ordinary } } })
    const { unmount } = renderAt(`/candidates/${d.short_id}`)
    expect(await screen.findByText(/would have held this back: it would never have been judged/)).toBeInTheDocument()
    expect(screen.getByText(/on 5 of the 7 days before/)).toBeInTheDocument()
    unmount()

    mockApi({ candidate: { ...d, candidate: { ...d.candidate, end: undefined, ordinary } } })
    const open = renderAt(`/candidates/${d.short_id}`)
    expect(await screen.findByText(/would hold this back from triage so far/)).toBeInTheDocument()
    open.unmount()

    mockApi({ candidate: { ...d, candidate: { ...d.candidate, ordinary: undefined } } })
    renderAt(`/candidates/${d.short_id}`)
    expect(await screen.findByText('Last active')).toBeInTheDocument()
    expect(screen.queryByText('Ordinary burst?')).not.toBeInTheDocument()
  })

  it('marks a finding a quiet rule kept from notifying', async () => {
    const d = fixtures.candidate
    const rule = { rule: 'dev-box', action: 'quiet' as const, reason: 'a sandbox' }
    mockApi({
      candidate: {
        ...d,
        candidate: { ...d.candidate, suppressed: rule },
        finding: { ...d.finding!, notified: false, would_notify: false, suppressed: rule },
      },
    })
    renderAt(`/candidates/${d.short_id}`)
    expect(await screen.findByText('quieted')).toHaveAttribute(
      'title',
      'Quieted by the suppression rule dev-box: a sandbox',
    )
    expect(screen.getByText(/quiets it: it’s judged, but never notifies/)).toBeInTheDocument()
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
