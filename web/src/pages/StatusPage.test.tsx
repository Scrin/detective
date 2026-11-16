import { screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { fixtures, mockApi, renderAt } from '../test/render'

describe('StatusPage', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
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
