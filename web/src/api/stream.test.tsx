import { act, renderHook } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import type { ReactNode } from 'react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { decodePixels, encodePixels } from '../lib/wall'
import { streamQuiet, streamRetry, streamURL, useDisplayStream, useStreamState, type WallData } from './stream'
import type { JuryPin } from './types'

/** An EventSource the test drives: it records what's opened, and sends what the test says. */
class FakeEventSource {
  static opened: FakeEventSource[] = []
  readonly url: string
  closed = false
  onerror: (() => void) | null = null
  private listeners = new Map<string, ((e: MessageEvent<string>) => void)[]>()

  constructor(url: string) {
    this.url = url
    FakeEventSource.opened.push(this)
  }

  addEventListener(name: string, f: (e: MessageEvent<string>) => void) {
    this.listeners.set(name, [...(this.listeners.get(name) ?? []), f])
  }

  close() {
    this.closed = true
  }

  send(name: string, data: unknown) {
    const e = new MessageEvent<string>(name, { data: JSON.stringify(data) })
    act(() => this.listeners.get(name)?.forEach((f) => f(e)))
  }

  fail() {
    act(() => this.onerror?.())
  }
}

const frame = (pixels: number[], layout = 1) => ({
  at: '2026-11-25T12:00:00Z',
  layout,
  pixels: encodePixels(new Uint8Array(pixels)),
  signals: [],
  ticker: { series: pixels.length, models: 0, lit: 0, anomalous: 0, scored: 0 },
})

function setup() {
  const client = new QueryClient()
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={client}>{children}</QueryClientProvider>
  )
  const hook = renderHook(
    ({ pin }: { pin?: JuryPin }) => {
      useDisplayStream(pin)
      return useStreamState()
    },
    { wrapper, initialProps: {} },
  )
  return { client, hook, last: () => FakeEventSource.opened[FakeEventSource.opened.length - 1]! }
}

describe('useDisplayStream', () => {
  beforeEach(() => {
    FakeEventSource.opened = []
    vi.stubGlobal('EventSource', FakeEventSource)
    vi.useFakeTimers()
  })
  afterEach(() => {
    vi.useRealTimers()
    vi.unstubAllGlobals()
  })

  it('fills the cache from the stream, applies the changed pixels, and says the displays are streamed', () => {
    const { client, hook, last } = setup()
    expect(last().url).toBe('/api/metricml/stream')
    expect(hook.result.current).toEqual({ wall: false, jury: false })
    last().send('wall', { layout: { version: 1, entities: [], jobs: [] }, frame: frame([2, 2, 2]) })
    expect(hook.result.current.wall).toBe(true)
    last().send('pixels', {
      at: '2026-11-25T12:00:01Z',
      layout: 1,
      changes: [2, 0x14],
      signals: [],
      ticker: frame([]).ticker,
    })
    const wall = client.getQueryData<WallData>(['wall'])
    expect(wall?.layout?.version).toBe(1)
    expect(Array.from(decodePixels(wall!.frame.pixels))).toEqual([2, 2, 0x14])
    last().send('jury', { key: 'a' })
    expect(hook.result.current.jury).toBe(true)
    expect(client.getQueryData(['jury', undefined, undefined])).toEqual({ key: 'a' })
    last().send('nojury', 'no series has been scored yet')
    expect(hook.result.current.jury).toBe(false)
    hook.unmount()
    expect(last().closed).toBe(true)
  })

  it('polls again after an error before the first event, and tries the stream again later', () => {
    const { hook, last } = setup()
    last().fail()
    expect(last().closed).toBe(true)
    expect(hook.result.current).toEqual({ wall: false, jury: false })
    act(() => vi.advanceTimersByTime(streamRetry))
    expect(FakeEventSource.opened).toHaveLength(2)
    expect(last().closed).toBe(false)
  })

  it('polls again when the stream says nothing, as when a proxy holds it back', () => {
    const { hook, last } = setup()
    last().send('wall', { frame: frame([2]) })
    act(() => vi.advanceTimersByTime(streamQuiet - 1))
    last().send('ping', null)
    act(() => vi.advanceTimersByTime(streamQuiet - 1))
    expect(hook.result.current.wall).toBe(true)
    act(() => vi.advanceTimersByTime(1))
    expect(last().closed).toBe(true)
    expect(hook.result.current.wall).toBe(false)
  })

  it('asks for the pinned series, and opens again when the pin moves', () => {
    const { hook, last } = setup()
    hook.rerender({ pin: { layout: 1, pixel: 7 } })
    expect(FakeEventSource.opened[0]!.closed).toBe(true)
    expect(last().url).toBe('/api/metricml/stream?pin_layout=1&pixel=7')
    // The key, once known, doesn't open it again, but goes with it the next time it opens.
    const opened = FakeEventSource.opened.length
    hook.rerender({ pin: { layout: 1, pixel: 7, key: 'load,host=a' } })
    expect(FakeEventSource.opened).toHaveLength(opened)
    expect(streamURL(3, { layout: 1, pixel: 7, key: 'load,host=a' })).toBe(
      '/api/metricml/stream?layout=3&pin_key=load%2Chost%3Da&pin_layout=1&pixel=7',
    )
  })

  it('leaves the displays polled without EventSource', () => {
    vi.stubGlobal('EventSource', undefined)
    const { hook } = setup()
    expect(hook.result.current).toEqual({ wall: false, jury: false })
    expect(FakeEventSource.opened).toHaveLength(0)
  })
})
