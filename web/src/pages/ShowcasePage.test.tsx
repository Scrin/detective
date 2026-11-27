import { fireEvent, screen, waitFor, within } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { fixtures, mockApi, renderAt } from '../test/render'

describe('ShowcasePage', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it("names a light's series on hover, once the pointer rests on it, from the pixel the wall asks for", async () => {
    const calls = mockApi()
    renderAt('/showcase')
    const wall = await screen.findByRole('img', { name: /LED wall/ })
    // Somewhere on the wall there's a light: move over it until the hover card shows.
    found: for (let y = 20; y < 560; y += 12) {
      for (let x = 20; x < 960; x += 12) {
        fireEvent.mouseMove(wall, { clientX: x, clientY: y })
        if (screen.queryByText('click to put it on trial')) break found
      }
    }
    const card = screen.getByText('click to put it on trial').parentElement!
    await waitFor(() => expect(card).toHaveTextContent('queue=orders'), { timeout: 2000 })
    expect(calls.filter((c) => c.url.startsWith('/api/metricml/pixel?'))).toHaveLength(1)
  })

  it('shows the wall, the jury on the newest unusual series, and the ticker', async () => {
    const calls = mockApi()
    renderAt('/showcase')
    expect(await screen.findByRole('img', { name: 'LED wall: 5 series, 1 lit now' })).toBeInTheDocument()
    const jury = screen.getByRole('region', { name: 'Jury' })
    expect(jury).toHaveTextContent(fixtures.jury.family)
    expect(jury).toHaveTextContent('autopilot, the newest unusual series')
    expect(jury).toHaveTextContent('shape and level')
    expect(jury).toHaveTextContent(
      `shape: ${fixtures.jury.verdict.agree} of ${fixtures.jury.verdict.voters} past their bar`,
    )
    expect(jury).toHaveTextContent(/anomalous since/)
    const v = fixtures.jury.verdict
    expect(
      screen.getByRole('img', {
        name: `${v.voters} of 18 models: anomaly, shape: ${v.agree}/${v.voters} past bar, level: ${v.level_agree}/${v.voters} out of range`,
      }),
    ).toBeInTheDocument()
    expect(screen.getByText('lit now').previousSibling).toHaveTextContent('1')
    expect(screen.getByRole('region', { name: 'Anomalies now' })).toHaveTextContent(
      /No findings with a metricml signal/,
    )
    // The first poll asks for the layout; the wall has it after that.
    expect(calls.some((c) => c.url === '/api/metricml/wall')).toBe(true)
  })

  it("logs the autopilot's picks, and pins one picked from the log by its key", async () => {
    const calls = mockApi()
    renderAt('/showcase')
    const log = await screen.findByRole('region', { name: 'Case log' })
    const pick = await within(log).findByRole('button', { name: new RegExp(fixtures.jury.family) })
    expect(pick).toHaveTextContent('shape and level')
    expect(pick).toHaveTextContent('newly lit')
    fireEvent.click(pick)
    await waitFor(() =>
      expect(
        calls.some((c) => {
          const q = new URL(c.url, 'http://localhost').searchParams
          return c.url.startsWith('/api/metricml/jury?') && q.get('key') === fixtures.jury.key
        }),
      ).toBe(true),
    )
  })

  it('groups the wall by another label, shows only the groups picked, and lays it out from the address', async () => {
    const calls = mockApi()
    renderAt('/showcase')
    const wallCalls = () => calls.filter((c) => c.url.startsWith('/api/metricml/wall')).map((c) => c.url)
    fireEvent.change(await screen.findByRole('combobox', { name: /Group by/ }), { target: { value: 'host' } })
    expect(await screen.findByText(/grouped by host/)).toBeInTheDocument()
    expect(wallCalls()).toContain('/api/metricml/wall?group=host')
    // Every host's series counted, shown or not, to pick from.
    fireEvent.click(screen.getByRole('button', { name: /every host/ }))
    const picker = screen.getByRole('group', { name: 'The host values shown' })
    expect(picker).toHaveTextContent(/h1\.example\.com\s*only\s*3/)
    expect(picker).toHaveTextContent(/h2\.example\.com\s*only\s*2/)
    fireEvent.click(within(picker).getByRole('checkbox', { name: 'h2.example.com' }))
    await waitFor(() => expect(wallCalls()).toContain('/api/metricml/wall?group=host&only=h1.example.com'))
    expect(await screen.findByRole('button', { name: /1 of 2 host values/ })).toBeInTheDocument()
    // The list stays open for more picks; the last group shown stays, as a wall of nothing isn't a choice.
    fireEvent.click(
      within(screen.getByRole('group', { name: 'The host values shown' })).getByRole('checkbox', {
        name: 'h1.example.com',
      }),
    )
    expect(
      within(screen.getByRole('group', { name: 'The host values shown' })).getByRole('checkbox', {
        name: 'h1.example.com',
      }),
    ).toBeChecked()
  })

  it('lays the wall out in one block when it is not grouped, from the address', async () => {
    const calls = mockApi()
    renderAt('/showcase?group=-')
    expect(await screen.findByText(/not grouped/)).toBeInTheDocument()
    expect(calls.some((c) => c.url === '/api/metricml/wall?group=-')).toBe(true)
    expect(calls.some((c) => c.url.startsWith('/api/metricml/jury?') && c.url.includes('group=-'))).toBe(true)
    expect(screen.queryByRole('button', { name: /every/ })).not.toBeInTheDocument()
  })

  it("says where the models don't run", async () => {
    mockApi({ displays: new Response('not available: the learned models run in detective run', { status: 501 }) })
    renderAt('/showcase')
    expect(await screen.findByText(/the learned models run in detective run/)).toBeInTheDocument()
  })

  it('links to the learned models from the navigation when they are on, and to the showcase from there', async () => {
    mockApi({ settings: { ...fixtures.settings, metricml: true } })
    renderAt('/status')
    fireEvent.click(await screen.findByRole('link', { name: 'Metric ML' }))
    fireEvent.click(await screen.findByRole('link', { name: 'Full screen displays' }))
    expect(await screen.findByRole('img', { name: /LED wall/ })).toBeInTheDocument()
  })
})
