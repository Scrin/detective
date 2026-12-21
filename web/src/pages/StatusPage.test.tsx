import { screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, describe, expect, it, vi } from 'vitest'
import type { RunnerStats, Status } from '../api/types'
import { fixtures, mockApi, renderAt } from '../test/render'

describe('StatusPage', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('names the licence, and links the source and the third-party notices, in the footer', async () => {
    mockApi()
    renderAt('/status')
    const footer = (await screen.findByText(/Detective is free software/)).closest('footer')!
    expect(
      within(footer).getByRole('link', { name: /GNU General Public License, version 3 or later/ }),
    ).toHaveAttribute('href', 'https://www.gnu.org/licenses/gpl-3.0.html')
    expect(within(footer).getByRole('link', { name: 'Source' })).toHaveAttribute(
      'href',
      'https://github.com/Scrin/detective',
    )
    expect(within(footer).getByRole('link', { name: 'Third-party notices' })).toHaveAttribute(
      'href',
      '/third-party-notices.txt',
    )
  })

  it('says nothing is wrong when there are no problems', async () => {
    mockApi()
    renderAt('/status')
    expect(await screen.findByText('Nothing is wrong now.')).toBeInTheDocument()
  })

  it('lists the problems, worst first, with since when and the metric to graph, as text', async () => {
    mockApi({
      status: {
        ...fixtures.status,
        problems: [
          {
            kind: 'reads_failing',
            text: 'Reads of logs of scope web fail, so what it covers sees nothing: <b>client error: 401</b>',
            since: '2026-11-06T12:00:00Z',
            metric: 'detective_reads_failing',
          },
          { kind: 'plain_credential', text: 'The credential for loki at loki.example.com:3100 goes over plain HTTP.' },
        ],
      },
    })
    renderAt('/status')
    const section = await screen.findByRole('region', { name: 'Problems now' })
    const items = within(section).getAllByRole('listitem')
    expect(items).toHaveLength(2)
    expect(items[0]).toHaveTextContent('<b>client error: 401</b>')
    expect(items[0]?.querySelector('b')).toBeNull()
    expect(within(items[0]!).getByText(/^since /)).toBeInTheDocument()
    expect(within(items[0]!).getByText('detective_reads_failing')).toBeInTheDocument()
    expect(items[1]).not.toHaveTextContent('since')
    expect(screen.queryByText('Nothing is wrong now.')).not.toBeInTheDocument()
  })

  it('shows how Detective is set up and what it counted, with the dashboard for their history', async () => {
    mockApi()
    renderAt('/status')
    const setup = (await screen.findByText('This Detective')).closest('section')!
    expect(within(setup).getByText('metrics.example.com')).toBeInTheDocument()
    expect(within(setup).getByText('example-model')).toBeInTheDocument()
    const triage = screen.getByText('Triage and the LLM').closest('section')!
    expect(within(triage).getByRole('link', { name: 'anomaly, warning' })).toHaveAttribute('href', '/findings/868c954e')
    expect(within(triage).getByText('rate_limited 1')).toBeInTheDocument()
    expect(within(triage).getByText('0.0004 EUR')).toBeInTheDocument()
    expect(within(triage).getAllByText('0.01 EUR')).toHaveLength(2)
    expect(within(triage).getByText('60%')).toBeInTheDocument()
    expect(screen.getByRole('link', { name: /Detective dashboard in Grafana/ })).toHaveAttribute(
      'href',
      'https://grafana.example.com/d/detective/detective?orgId=1',
    )
  })

  it('says how to count what the LLM costs when nothing gives a cost', async () => {
    const st: RunnerStats = structuredClone(fixtures.status.stats!)
    st.llm = {
      ...st.llm,
      priced: false,
      currency: undefined,
      purposes: st.llm.purposes.map((p) => ({ ...p, cost: 0 })),
    }
    mockApi({ status: { ...fixtures.status, stats: st } })
    renderAt('/status')
    const triage = (await screen.findByText('Triage and the LLM')).closest('section')!
    expect(within(triage).getByText(/not counted: give the models prices in llm.prices/)).toBeInTheDocument()
    expect(within(triage).queryByText('Cost')).toBeNull()
  })

  it('names the models whose requests have no cost', async () => {
    const st: RunnerStats = structuredClone(fixtures.status.stats!)
    st.llm = { ...st.llm, unpriced: ['example-model'] }
    mockApi({ status: { ...fixtures.status, stats: st } })
    renderAt('/status')
    const triage = (await screen.findByText('Triage and the LLM')).closest('section')!
    expect(within(triage).getByText(/none for example-model: give it a price in llm.prices/)).toBeInTheDocument()
  })

  it('shows the learned models, with a link to their page, when metricml is on', async () => {
    mockApi()
    renderAt('/status')
    const card = (await screen.findByText('Metric ML', { selector: 'h2' })).closest('section')!
    expect(within(card).getByText('15,600')).toBeInTheDocument()
    expect(
      within(card).getByText(/15,200 series' models restored from the store, 15,100 of them where they stood/),
    ).toBeInTheDocument()
    expect(within(card).getByText(/held back by the cap of 10 a day/)).toBeInTheDocument()
    expect(
      within(card).getByText(/3 as their family only joins, 1 as they began just after a change/),
    ).toBeInTheDocument()
    expect(within(card).getByText(/2 alone, 1 led, 9 joined/)).toBeInTheDocument()
    expect(within(card).getByText('400 waiting')).toBeInTheDocument()
    expect(within(card).getByText(/about 25 min left/)).toBeInTheDocument()
    expect(
      within(card).getByText(/1,200 read, 300 with nothing to learn from, 30 not in the metrics store/),
    ).toBeInTheDocument()
    expect(within(card).getByRole('link', { name: 'The learned models' })).toHaveAttribute('href', '/metricml')
  })

  it('shows the alerts firing and the enrichments against their cap, when alerts are on', async () => {
    mockApi()
    renderAt('/status')
    const card = (await screen.findByText('Alerts', { selector: 'h2' })).closest('section')!
    expect(within(card).getByText('Firing').nextSibling).toHaveTextContent('2')
    expect(within(card).getByText('Enrichments, last 24 hours').nextSibling).toHaveTextContent('1 of 50 a day')
  })

  it('lists the alerts firing under Delivery, the longest first, each linking its finding by title', async () => {
    const status: Status = structuredClone(fixtures.status)
    const f = fixtures.findings[0]!
    status.stats!.delivery.firing = [
      { finding: f.short_id, severity: 'warning', since: '2026-11-04T09:00:00Z' },
      { finding: 'deadbeef', severity: 'critical', since: '2026-11-06T09:00:00Z', shadow: true },
    ]
    mockApi({ status })
    renderAt('/status')
    const card = (await screen.findByText('Delivery', { selector: 'h2' })).closest('section')!
    const first = await within(card).findByRole('link', { name: f.verdict.title })
    expect(first).toHaveAttribute('href', `/findings/${f.short_id}`)
    const [, oldest, newest] = within(card).getAllByRole('row')
    expect(oldest).toContainElement(first)
    expect(within(newest!).getByRole('link', { name: 'deadbeef' })).toBeInTheDocument()
    expect(within(newest!).getByText(', would be in shadow mode')).toBeInTheDocument()
  })

  it('hides the card without metricml', async () => {
    mockApi({ status: { ...fixtures.status, stats: { ...fixtures.status.stats, metricml: undefined } } })
    renderAt('/status')
    await screen.findByText('This Detective')
    expect(screen.queryByText('Metric ML', { selector: 'h2' })).not.toBeInTheDocument()
  })

  it("lists every signal with the runner's numbers and the store's candidates, sortable, and the skipped ones", async () => {
    mockApi()
    renderAt('/status')
    const table = (await screen.findByText('Signals', { selector: 'h2' })).closest('section')!
    const rows = () => within(table).getAllByRole('row').slice(1) as HTMLTableRowElement[]
    // By candidates in the store first: span_latency took part in 2, container_stopped in 2 too; then by name.
    expect(rows().map((r) => r.cells[0]?.textContent)).toEqual(['container_stopped', 'span_latency', 'kube_restarts'])
    expect(rows()[1]).toHaveTextContent('deviation, shift')
    expect(rows()[2]).toHaveTextContent('skipped: no kube_pod_container_status_restarts_total series')
    await userEvent.click(within(table).getByRole('button', { name: 'Series' }))
    expect(rows().map((r) => r.cells[0]?.textContent)).toEqual(['container_stopped', 'span_latency', 'kube_restarts'])
    await userEvent.click(within(table).getByRole('button', { name: 'Time' }))
    expect(rows()[0]?.cells[0]?.textContent).toBe('span_latency')
  })

  it('under detective serve, shows what the store holds and says the rest needs a running Detective', async () => {
    mockApi({
      status: { ...fixtures.status, phase: 'serve: showing a store, not watching', stats: undefined, signals: null },
    })
    renderAt('/status')
    expect(await screen.findByText(/detective serve shows a store/)).toBeInTheDocument()
    expect(screen.queryByText('This Detective')).not.toBeInTheDocument()
    const store = (await screen.findByText('The store', { selector: 'h2' })).closest('section')!
    expect(within(store).getByText('judgements')).toBeInTheDocument()
    expect(within(store).getByText(/PostgreSQL 18\.1/)).toBeInTheDocument()
    const judgements = within(store).getByText('judgements').closest('tr')!
    expect(judgements).toHaveTextContent('16.4 kB')
    expect(screen.getByText('span_latency')).toBeInTheDocument()
  })

  it('shows the log levels and changes them for a while, marked as the web UI', async () => {
    const calls = mockApi()
    renderAt('/status')
    expect(await screen.findByText(/back to the configured levels/)).toBeInTheDocument()
    expect(screen.getByText('(llm: trace)')).toBeInTheDocument()
    expect(screen.getByText('configured: info')).toBeInTheDocument()

    await userEvent.selectOptions(screen.getByRole('combobox', { name: /Level/ }), 'notice')
    await userEvent.selectOptions(screen.getByRole('combobox', { name: /for/ }), '15m')
    await userEvent.click(screen.getByRole('button', { name: 'Apply' }))
    const put = calls.find((c) => c.init?.method === 'PUT')
    expect(put?.url).toBe('/api/log')
    const headers = new Headers(put?.init?.headers)
    expect(headers.get('Content-Type')).toBe('application/json')
    expect(headers.get('X-Detective-Client')).toBe('web-ui')
    expect(JSON.parse(put?.init?.body as string)).toEqual({ level: 'notice', components: { llm: 'trace' }, for: '15m' })

    await userEvent.click(screen.getByRole('button', { name: 'Back to configured' }))
    expect(calls.some((c) => c.url === '/api/log' && c.init?.method === 'DELETE')).toBe(true)
  })
})
