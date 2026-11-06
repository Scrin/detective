import { screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { fixtures, mockApi, renderAt } from '../test/render'

describe('FindingPage', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('shows the verdict with its evidence, signals and history', async () => {
    mockApi()
    const d = fixtures.detail
    renderAt(`/findings/${d.finding.short_id}`)
    expect(await screen.findByRole('heading', { name: d.finding.verdict.title })).toBeInTheDocument()
    expect(screen.getByText(d.case!.verdict!.causes![0]!.text)).toBeInTheDocument()
    expect(screen.getByText(d.finding.problems![0]!)).toBeInTheDocument()
    expect(screen.getByText(d.candidate!.signals[1]!.summary)).toBeInTheDocument()
    expect(screen.getByText(d.past[0]!.verdict.title)).toBeInTheDocument()
    expect(screen.getByText(d.finding.trace_id!)).toBeInTheDocument()

    // A cause's evidence chip opens that item; redaction placeholders show as they are.
    expect(screen.queryByText(/<ip:3f2a9c>/)).not.toBeInTheDocument()
    await userEvent.click(screen.getByRole('button', { name: 'E3' }))
    expect(screen.getByText(/<ip:3f2a9c>/)).toBeInTheDocument()
  })

  it('says whether a finding needs a verdict, and helps choose one', async () => {
    mockApi()
    renderAt(`/findings/${fixtures.detail.finding.short_id}`)
    expect(await screen.findByText(/This one would have notified/)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /Useful/ })).toHaveAttribute('title', expect.stringMatching(/attention/))
    expect(screen.queryByText(/The note is for people/)).not.toBeInTheDocument()
    await userEvent.click(screen.getByRole('button', { name: 'Which one?' }))
    expect(screen.getByText(/The note is for people/)).toBeInTheDocument()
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

  it('says when a finding doesn’t exist', async () => {
    mockApi()
    renderAt('/findings/nope')
    expect(await screen.findByText(/Couldn’t load finding nope/)).toBeInTheDocument()
  })
})
