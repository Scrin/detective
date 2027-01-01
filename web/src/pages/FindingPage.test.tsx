import { screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { fixtures, mockApi, renderAt } from '../test/render'

describe('FindingPage', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('keeps Findings current in the navigation, as Candidates is on a candidate', async () => {
    mockApi()
    renderAt(`/findings/${fixtures.detail.finding.short_id}`)
    await screen.findByRole('heading', { name: fixtures.detail.finding.verdict.title })
    const nav = screen.getByRole('navigation')
    expect(within(nav).getByRole('link', { name: 'Findings' })).toHaveAttribute('aria-current', 'page')
    expect(within(nav).getByRole('link', { name: 'Candidates' })).not.toHaveAttribute('aria-current')
  })

  it('shows the alerts that joined, with their labels and the judgement sent beside them', async () => {
    const d = fixtures.detailAlert
    mockApi({ detail: d })
    renderAt(`/findings/${fixtures.detail.finding.short_id}`)
    const panel = (await screen.findByText('Alerts', { selector: 'h2' })).closest('section')!
    expect(within(panel).getByText('DiskAlmostFull')).toBeInTheDocument()
    expect(within(panel).getByText('mountpoint=/var')).toBeInTheDocument()
    expect(within(panel).getByText(/^The nightly backup wrote its dumps to \/var/)).toBeInTheDocument()
    expect(within(panel).getByText(/^Judgement sent beside them .*; ended /)).toBeInTheDocument()
  })

  it('shows the note of a judgement made after the alert had ended, which its enrichment never carried', async () => {
    const d = structuredClone(fixtures.detailAlert)
    d.finding.judgement = 2
    mockApi({ detail: d })
    renderAt(`/findings/${fixtures.detail.finding.short_id}`)
    const panel = (await screen.findByText('Alerts', { selector: 'h2' })).closest('section')!
    expect(within(panel).getByText(/^The nightly backup wrote its dumps to \/var/)).toBeInTheDocument()
  })

  it('shows no note on a firing alert whose enrichment carried another judgement than this one', async () => {
    const d = structuredClone(fixtures.detailAlert)
    d.finding.enrichments = d.finding.enrichments!.map((e) => ({ ...e, judgement: 2, end: undefined }))
    mockApi({ detail: d })
    renderAt(`/findings/${fixtures.detail.finding.short_id}`)
    const panel = (await screen.findByText('Alerts', { selector: 'h2' })).closest('section')!
    expect(within(panel).getByText('DiskAlmostFull')).toBeInTheDocument()
    expect(within(panel).queryByText(/The nightly backup wrote its dumps/)).not.toBeInTheDocument()
  })

  it('says when a finding’s alert was resolved before the finding ended, and why', async () => {
    const d = structuredClone(fixtures.detail)
    Object.assign(d.finding, {
      notified: true,
      alert_start: '2026-11-06T09:40:00Z',
      alert_end: '2026-11-06T09:45:00Z',
      alert_end_reason: 'rejudged',
    })
    mockApi({ detail: d })
    renderAt(`/findings/${d.finding.short_id}`)
    expect(
      await screen.findByText(/^Its alert was resolved .*: judged again as no longer worth notifying$/),
    ).toBeInTheDocument()
  })

  it('says when noise resolved a finding’s alert, and what notifies again', async () => {
    const d = structuredClone(fixtures.detail)
    Object.assign(d.finding, {
      notified: true,
      alert_start: '2026-11-06T09:40:00Z',
      alert_end: '2026-11-06T09:45:00Z',
      alert_end_reason: 'noise',
      noise_severity: 'warning',
      noise_judgement: 2,
    })
    mockApi({ detail: d })
    renderAt(`/findings/${d.finding.short_id}`)
    expect(
      await screen.findByText(
        /^Its alert was resolved .*: marked noise, so it notifies again only if judged more severe than warning$/,
      ),
    ).toBeInTheDocument()
  })

  it('marks a recheck of a long-firing alert on the timeline and among the judgements', async () => {
    const d = structuredClone(fixtures.detail)
    Object.assign(d.finding, { recheck: true, rechecks: 1 })
    mockApi({ detail: d })
    renderAt(`/findings/${d.finding.short_id}`)
    const timeline = (await screen.findByText('Timeline', { selector: 'h2' })).closest('section')!
    expect(within(timeline).getByText(/^verdict .*, checked again /)).toBeInTheDocument()
    expect(screen.getByText('a check that its alert, firing since, still deserved it')).toBeInTheDocument()
  })

  it('says since when the daily cap holds a finding back, and that it notifies once there’s room', async () => {
    const d = structuredClone(fixtures.detail)
    Object.assign(d.finding, { held_back: '2026-11-06T09:40:00Z', end: undefined })
    mockApi({ detail: d })
    renderAt(`/findings/${d.finding.short_id}`)
    expect(
      await screen.findByText(
        /^Held back by the daily cap since .*: it notifies once the cap has room, if it still qualifies$/,
      ),
    ).toBeInTheDocument()
  })

  it('says since when a finding’s alert fires, and nothing for one that never notified', async () => {
    const d = structuredClone(fixtures.detail)
    Object.assign(d.finding, { notified: true, alert_start: '2026-11-06T09:40:00Z', end: undefined })
    mockApi({ detail: d })
    renderAt(`/findings/${d.finding.short_id}`)
    expect(await screen.findByText(/^Its alert is firing since /)).toBeInTheDocument()
  })

  it('has no alerts panel for a finding no alert joined', async () => {
    mockApi()
    renderAt(`/findings/${fixtures.detail.finding.short_id}`)
    await screen.findByRole('heading', { name: fixtures.detail.finding.verdict.title })
    expect(screen.queryByText('Alerts', { selector: 'h2' })).not.toBeInTheDocument()
    expect(screen.queryByText(/^Its alert /)).not.toBeInTheDocument()
  })

  it('shows when each signal came and when the verdicts were made, on one timeline', async () => {
    mockApi()
    renderAt(`/findings/${fixtures.detail.finding.short_id}`)
    const timeline = (await screen.findByText('Timeline', { selector: 'h2' })).closest('section')!
    const bars = within(timeline).getAllByRole('img')
    expect(bars).toHaveLength(2)
    expect(bars[0]).toHaveAccessibleName(/^shift span_latency, /)
    expect(bars[1]).toHaveAccessibleName(/^template rate\/41, /)
    // Judged first on the latency alone, and again when postgres's errors joined.
    expect(within(timeline).getByText(/^verdict 6 Nov, 11:38, judged again 6 Nov, 11:43$/)).toBeInTheDocument()
    expect(screen.getByText('3 min after it started')).toBeInTheDocument()
  })

  it('shows the verdict with its evidence, signals and history', async () => {
    mockApi()
    const d = fixtures.detail
    renderAt(`/findings/${d.finding.short_id}`)
    expect(await screen.findByRole('heading', { name: d.finding.verdict.title })).toBeInTheDocument()
    expect(screen.getByText(d.case!.verdict!.causes![0]!.text)).toBeInTheDocument()
    // What the judgement cost, at the configured prices, and how much of its prompt the provider had cached.
    expect(screen.getByTitle('at llm.prices')).toHaveTextContent(', 0.00076 EUR')
    expect(
      screen.getByText(/9,120 prompt \(5,400 cached\) and 640 completion tokens \(410 reasoning\)/),
    ).toBeInTheDocument()
    // The cause the verifier dropped keeps the model's number, 2, collapsed with why, rather than as a note apart.
    const why = d.finding.problems![0]!.replace(/^cause 2 dropped: /, '')
    expect(screen.queryByText(d.finding.problems![0]!)).not.toBeInTheDocument()
    const dropped = screen.getByText(`Dropped by the verifier: ${why}`)
    const droppedText = screen.getByText(d.case!.answer!.causes![1]!.text)
    expect(droppedText).not.toBeVisible()
    await userEvent.click(dropped)
    expect(droppedText).toBeVisible()
    // Postgres's signal, in the signals and as what joined before the latest judgement.
    expect(screen.getAllByText(d.candidate!.signals[1]!.summary)).toHaveLength(2)
    expect(screen.getByText(d.past[0]!.verdict.title)).toBeInTheDocument()
    expect(screen.getByText(d.finding.trace_id!)).toBeInTheDocument()

    // It was judged again after postgres's timeouts joined: the first judgement with its feedback, and the signal.
    expect(screen.getByText(d.earlier[0]!.verdict.title)).toBeInTheDocument()
    expect(screen.getByText(`“${d.earlier[0]!.feedback_note}”`)).toBeInTheDocument()
    expect(screen.getByText('joined, judged again')).toBeInTheDocument()

    // Links into Grafana: each signal's, in a new tab, saying where they go; and the trace.
    const query = screen.getByRole('link', { name: 'Query in Grafana' })
    expect(query).toHaveAttribute('href', d.links!.signals[0]![0]!.url)
    expect(query).toHaveAttribute('target', '_blank')
    expect(query).toHaveAttribute('rel', 'noopener noreferrer')
    expect(query).toHaveAttribute('title', 'Opens in Grafana at grafana.example.com, org 1')
    expect(screen.getByRole('link', { name: 'Logs in Grafana' })).toHaveAttribute('href', d.links!.signals[1]![0]!.url)
    expect(screen.getByRole('link', { name: 'Trace in Grafana' })).toHaveAttribute('href', d.links!.trace)

    // A cause's evidence chip opens that item; redaction placeholders show as they are.
    expect(screen.queryByText(/<ip:3f2a9c>/)).not.toBeInTheDocument()
    await userEvent.click(screen.getByRole('button', { name: 'E3' }))
    expect(screen.getByText(/<ip:3f2a9c>/)).toBeInTheDocument()
  })

  it('says when the trial rule for ordinary bursts would have triaged it after all, and why', async () => {
    mockApi()
    renderAt(`/findings/${fixtures.detail.finding.short_id}`)
    expect(await screen.findByText(/would have held this back at first, and triaged it from/)).toBeInTheDocument()
    expect(screen.getByText(/isn't a burst: the template detector found it/)).toBeInTheDocument()
  })

  it('says whether a finding needs a verdict, and helps choose one', async () => {
    mockApi()
    renderAt(`/findings/${fixtures.detail.finding.short_id}`)
    expect(await screen.findByText(/This one would have notified/)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /Useful/ })).toHaveAttribute('title', expect.stringMatching(/attention/))
    expect(screen.queryByText(/Your note goes to the LLM/)).not.toBeInTheDocument()
    await userEvent.click(screen.getByRole('button', { name: 'Which one?' }))
    expect(screen.getByText(/Your note goes to the LLM/)).toBeInTheDocument()
  })

  it('records feedback from a key press, as JSON', async () => {
    const calls = mockApi()
    renderAt(`/findings/${fixtures.detail.finding.short_id}`)
    await screen.findByRole('heading', { name: fixtures.detail.finding.verdict.title })
    await userEvent.type(screen.getByPlaceholderText(/Note/), 'real regression')
    await userEvent.click(document.body)
    await userEvent.keyboard('1')
    const post = calls.find((c) => c.init?.method === 'POST')
    expect(post?.url).toBe(`/api/findings/${fixtures.detail.finding.short_id}/feedback`)
    expect(new Headers(post?.init?.headers).get('Content-Type')).toBe('application/json')
    expect(JSON.parse(post?.init?.body as string)).toEqual({ feedback: 'useful', note: 'real regression' })
  })

  it('shows no links without Grafana, and none that isn’t http', async () => {
    mockApi({
      detail: { ...fixtures.detail, links: { signals: [[{ name: 'query', url: 'javascript:alert(1)' }], []] } },
    })
    renderAt(`/findings/${fixtures.detail.finding.short_id}`)
    expect(await screen.findByText('Query in Grafana')).toBeInTheDocument()
    expect(screen.queryByRole('link', { name: 'Query in Grafana' })).not.toBeInTheDocument()
    expect(screen.getByText(fixtures.detail.finding.trace_id!)).toBeInTheDocument()
    expect(screen.queryByRole('link', { name: 'Trace in Grafana' })).not.toBeInTheDocument()
  })

  it('says when a finding doesn’t exist', async () => {
    mockApi()
    renderAt('/findings/nope')
    expect(await screen.findByText(/Couldn’t load finding nope/)).toBeInTheDocument()
  })
})
