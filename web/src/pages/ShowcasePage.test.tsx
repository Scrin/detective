import { fireEvent, screen } from '@testing-library/react'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { fixtures, mockApi, renderAt } from '../test/render'

describe('ShowcasePage', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('shows the wall, the jury on the hottest series, and the ticker', async () => {
    const calls = mockApi()
    renderAt('/showcase')
    expect(await screen.findByRole('img', { name: 'LED wall: 4 series, 1 lit now' })).toBeInTheDocument()
    const jury = screen.getByRole('region', { name: 'Jury' })
    expect(jury).toHaveTextContent(fixtures.jury.family)
    expect(jury).toHaveTextContent('autopilot, the hottest lit series')
    expect(jury).toHaveTextContent('shape and level')
    expect(jury).toHaveTextContent(`${fixtures.jury.verdict.agree} of ${fixtures.jury.verdict.voters} agree on shape`)
    expect(jury).toHaveTextContent(/anomalous since/)
    expect(screen.getByRole('img', { name: /models: anomaly, unanimous/ })).toBeInTheDocument()
    expect(screen.getByText('lit now').previousSibling).toHaveTextContent('1')
    expect(screen.getByRole('region', { name: 'Anomalies now' })).toHaveTextContent(
      /No findings with a metricml signal/,
    )
    // The first poll asks for the layout; the wall has it after that.
    expect(calls.some((c) => c.url === '/api/metricml/wall')).toBe(true)
  })

  it("says where the models don't run", async () => {
    mockApi({ displays: new Response('not available: the learned models run in detective run', { status: 501 }) })
    renderAt('/showcase')
    expect(await screen.findByText(/the learned models run in detective run/)).toBeInTheDocument()
  })

  it('links to the showcase from the navigation when the models are on', async () => {
    mockApi({ settings: { ...fixtures.settings, metricml: true } })
    renderAt('/status')
    const link = await screen.findByRole('link', { name: 'Showcase' })
    fireEvent.click(link)
    expect(await screen.findByRole('img', { name: /LED wall/ })).toBeInTheDocument()
  })
})
