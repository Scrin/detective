import { screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { mockApi, renderAt } from '../test/render'

describe('StatusPage', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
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
