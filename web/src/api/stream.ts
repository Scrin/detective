import { useEffect, useRef, useSyncExternalStore } from 'react'
import { useQueryClient } from '@tanstack/react-query'
import { applyPixels } from '../lib/wall'
import { displayParams } from './client'
import type { JuryPin, JuryView, PixelsEvent, WallDisplay, WallFrame, WallLayout, WallView } from './types'

/** The wall as the query cache keeps it: the frame, and the layout, which comes only when it changes. */
export interface WallData {
  layout?: WallLayout
  frame: WallFrame
}

/** Whether the live displays come by the stream now, the wall and the jury apart: the jury has none to send until a
 * series has been scored, and polling it shows why. While they do, they aren't polled. */
export interface StreamState {
  wall: boolean
  jury: boolean
}

const off: StreamState = { wall: false, jury: false }
let state = off
const listeners = new Set<() => void>()

function setState(next: StreamState) {
  if (next.wall === state.wall && next.jury === state.jury) return
  state = next
  listeners.forEach((l) => l())
}

function subscribe(l: () => void) {
  listeners.add(l)
  return () => listeners.delete(l)
}

/** Whether the live displays come by the stream now. */
export const useStreamState = () => useSyncExternalStore(subscribe, () => state)

/** How long the stream may say nothing, its pings included, before it's taken as held back, as by a reverse proxy
 * that buffers it; and how long the displays are polled before the stream is tried again. */
export const streamQuiet = 40_000
export const streamRetry = 120_000

/** A display as part of a query's key: the same for the same display, whichever order its groups were picked in. */
export const displayKey = (d: WallDisplay): string =>
  JSON.stringify([d.group ?? '', d.only ? [...d.only].sort() : null])

/** The display a key is of. */
const fromKey = (k: string): WallDisplay => {
  const [group, only] = JSON.parse(k) as [string, string[] | null]
  return { group: group || undefined, only: only ?? undefined }
}

/** The stream's address: the display, the layout the wall has, so the first frame comes without it when it's the
 * same, and the jury's pin. */
export function streamURL(display: WallDisplay, layout: number | undefined, pin?: JuryPin): string {
  const q = new URLSearchParams()
  if (layout !== undefined) q.set('layout', String(layout))
  if (pin?.key) q.set('pin_key', pin.key)
  if (pin) {
    q.set('pin_layout', String(pin.layout))
    q.set('pixel', String(pin.pixel))
  }
  const s = displayParams(display, q).toString()
  return `/api/metricml/stream${s ? `?${s}` : ''}`
}

/** Keeps the display's wall and jury as the models change, from the server's event stream, into the query cache
 * useWall and useJury read, which stop polling while it flows. Another display opens the stream again. Without EventSource, after an error before the stream's first
 * event, after three in a row, or when it says nothing for streamQuiet, they're polled again, and the stream is tried
 * again after streamRetry. A new pin opens the stream again; its key, learnt later, doesn't, as the stream follows the
 * series by its key by itself, but goes with it when the stream opens again. */
export function useDisplayStream(display: WallDisplay, pin?: JuryPin) {
  const client = useQueryClient()
  const dk = displayKey(display)
  const pinLayout = pin?.layout
  const pixel = pin?.pixel
  const pinKey = useRef(pin?.key)
  useEffect(() => {
    pinKey.current = pin?.key
  })
  useEffect(() => {
    if (typeof EventSource === 'undefined') return
    const wallKey = ['wall', dk]
    const juryKey = ['jury', dk, pinLayout, pixel]
    let es: EventSource | undefined
    let quiet: ReturnType<typeof setTimeout> | undefined
    let retry: ReturnType<typeof setTimeout> | undefined
    let heard = false
    let errors = 0

    const fallBack = () => {
      es?.close()
      es = undefined
      clearTimeout(quiet)
      setState(off)
      retry = setTimeout(open, streamRetry)
    }
    const alive = () => {
      heard = true
      errors = 0
      clearTimeout(quiet)
      quiet = setTimeout(fallBack, streamQuiet)
    }
    const data = <T>(e: Event) => JSON.parse((e as MessageEvent<string>).data) as T

    function open() {
      const pin =
        pinLayout === undefined || pixel === undefined ? undefined : { layout: pinLayout, pixel, key: pinKey.current }
      const known = client.getQueryData<WallData>(wallKey)?.layout?.version
      es = new EventSource(streamURL(fromKey(dk), known, pin))
      heard = false
      clearTimeout(quiet)
      quiet = setTimeout(fallBack, streamQuiet)
      es.addEventListener('wall', (e) => {
        alive()
        const v = data<WallView>(e)
        client.setQueryData<WallData>(wallKey, (prev) => ({ layout: v.layout ?? prev?.layout, frame: v.frame }))
        setState({ ...state, wall: true })
      })
      es.addEventListener('pixels', (e) => {
        alive()
        const ev = data<PixelsEvent>(e)
        client.setQueryData<WallData>(wallKey, (prev) => {
          const frame = prev && applyPixels(prev.frame, ev)
          return frame ? { ...prev, frame } : prev
        })
      })
      es.addEventListener('jury', (e) => {
        alive()
        client.setQueryData<JuryView>(juryKey, data<JuryView>(e))
        setState({ ...state, jury: true })
      })
      es.addEventListener('nojury', () => {
        alive()
        setState({ ...state, jury: false })
      })
      es.addEventListener('ping', alive)
      es.onerror = () => {
        errors++
        if (!heard || errors >= 3) fallBack()
      }
    }

    open()
    return () => {
      es?.close()
      clearTimeout(quiet)
      clearTimeout(retry)
      setState(off)
    }
  }, [client, dk, pinLayout, pixel])
}
