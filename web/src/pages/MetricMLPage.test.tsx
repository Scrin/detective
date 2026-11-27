import { fireEvent, screen, within } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { fixtures, mockApi, renderAt } from '../test/render'

describe('MetricMLPage', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('shows the totals, the series by state and the charts of the day', async () => {
    mockApi()
    renderAt('/metricml')
    const o = fixtures.mlOverview
    expect(await screen.findByText('Anomalous now', { selector: 'div' })).toBeInTheDocument()
    expect(screen.getByRole('img', { name: 'series by state' })).toBeInTheDocument()
    // The golden overview comes from models outside the runner, so its day has no points yet.
    expect(screen.getAllByText(/No points yet/)).toHaveLength(9)
    expect(screen.getByRole('button', { name: /Anomalous now/ })).toHaveTextContent(String(o.totals.anomalous))
  })

  it('lists the families, filtered', async () => {
    mockApi()
    renderAt('/metricml?tab=families')
    const table = await screen.findByRole('table')
    expect(within(table).getByText('queue_depth')).toBeInTheDocument()
    expect(within(table).getByText('requests_total')).toBeInTheDocument()
    fireEvent.change(screen.getByRole('searchbox', { name: 'Filter families' }), { target: { value: 'queue' } })
    expect(within(table).queryByText('requests_total')).not.toBeInTheDocument()
  })

  it("gives each family's candidates of the last days, with their feedback, and sorts by them", async () => {
    mockApi()
    renderAt('/metricml?tab=families')
    const table = await screen.findByRole('table')
    expect(within(table).getByRole('button', { name: 'Candidates, 7 d' })).toBeInTheDocument()
    // The golden overview's store has one candidate the queue's signal joined, its finding marked useful.
    const queue = within(table).getByText('queue_depth').closest('tr')!
    expect([...queue.querySelectorAll('td')].slice(-4).map((td) => td.textContent)).toEqual(['1', '1', '0', '0'])
    const requests = within(table).getByText('requests_total').closest('tr')!
    expect([...requests.querySelectorAll('td')].slice(-4).map((td) => td.textContent)).toEqual(['–', '–', '–', '–'])
    fireEvent.click(within(table).getByRole('button', { name: 'Candidates, 7 d' }))
    expect(within(table).getAllByRole('row')[1]).toHaveTextContent('queue_depth')
  })

  it("has the wall's controls on its displays, which keep to the tab", async () => {
    const calls = mockApi()
    renderAt('/metricml?tab=displays')
    fireEvent.change(await screen.findByRole('combobox', { name: /Group by/ }), { target: { value: 'host' } })
    expect(await screen.findByRole('button', { name: /every host/ })).toBeInTheDocument()
    expect(calls.some((c) => c.url === '/api/metricml/wall?group=host')).toBe(true)
    expect(screen.getByRole('button', { name: 'Displays' })).toHaveAttribute('aria-current', 'page')
  })

  it('lists the series anomalous now, linking to each', async () => {
    mockApi()
    renderAt('/metricml?tab=anomalous')
    const row = fixtures.mlOverview.anomalous[0]!
    const link = await screen.findByRole('link', { name: row.query })
    expect(link).toHaveAttribute('href', `/metricml/series?key=${encodeURIComponent(row.key)}`)
    fireEvent.click(link)
    expect(await screen.findByRole('heading', { name: fixtures.mlSeries.query })).toBeInTheDocument()
    expect(screen.getByText(/anomalous since/i)).toBeInTheDocument()
    expect(screen.getByRole('img', { name: 'its values against the usual range' })).toBeInTheDocument()
    expect(screen.getByText(/models, oldest first/)).toBeInTheDocument()
  })
})
