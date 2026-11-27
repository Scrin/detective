import { useEffect, useRef, useState } from 'react'
import { useSearchParams } from 'react-router'
import { useSettings } from '../api/queries'
import { displayKey } from '../api/stream'
import type { WallDisplay } from '../api/types'

/** The configured timezone, or the browser's until the settings arrive. */
export function useTimezone(): string {
  const settings = useSettings()
  return settings.data?.timezone ?? Intl.DateTimeFormat().resolvedOptions().timeZone
}

/** The current time, updated every interval, for "4 min ago" and "ongoing". */
export function useNow(interval = 30_000): number {
  const [now, setNow] = useState(() => Date.now())
  useEffect(() => {
    const id = setInterval(() => setNow(Date.now()), interval)
    return () => clearInterval(id)
  }, [interval])
  return now
}

/** Whether a key press belongs to a text field or comes with a modifier, so shortcuts leave it alone. */
function typing(e: KeyboardEvent): boolean {
  const el = e.target as HTMLElement | null
  return e.ctrlKey || e.metaKey || e.altKey || !!el?.closest('input, textarea, select, [contenteditable="true"]')
}

/** Calls handlers[e.key] for key presses outside text fields; Escape works everywhere. */
export function useHotkeys(handlers: Record<string, (e: KeyboardEvent) => void>) {
  const latest = useRef(handlers)
  useEffect(() => {
    latest.current = handlers
  })
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      const handler = latest.current[e.key]
      if (!handler || (typing(e) && e.key !== 'Escape')) return
      e.preventDefault()
      handler(e)
    }
    window.addEventListener('keydown', onKey)
    return () => window.removeEventListener('keydown', onKey)
  }, [])
}

/** Sets the browser tab's title to "title · Detective" while the page shows, or "Detective" without one. */
export function useTitle(title: string | undefined) {
  useEffect(() => {
    document.title = title ? `${title} · Detective` : 'Detective'
  }, [title])
}

/**
 * Whether the screen is at least Tailwind's md breakpoint wide: for what CSS can't switch, such as how many columns
 * a table cell spans. Without matchMedia, as in tests, it's wide.
 */
export function useWide(): boolean {
  const query = '(min-width: 48rem)'
  const [wide, setWide] = useState(() => typeof window.matchMedia !== 'function' || window.matchMedia(query).matches)
  useEffect(() => {
    if (typeof window.matchMedia !== 'function') return
    const m = window.matchMedia(query)
    const on = () => setWide(m.matches)
    m.addEventListener('change', on)
    return () => m.removeEventListener('change', on)
  }, [])
  return wide
}

/** The LED wall's display, from the address: group, the label it's grouped by, and only, once for each group shown.
 * Changing it keeps the rest of the address and replaces its entry, so picking groups one by one doesn't fill the
 * history. */
export function useWallDisplay(): [WallDisplay, (d: WallDisplay) => void] {
  const [params, setParams] = useSearchParams()
  const display: WallDisplay = {
    group: params.get('group') || undefined,
    only: params.has('only') ? params.getAll('only') : undefined,
  }
  const set = (d: WallDisplay) =>
    setParams(
      (prev) => {
        const next = new URLSearchParams(prev)
        next.delete('group')
        next.delete('only')
        if (d.group) next.set('group', d.group)
        for (const v of d.only ?? []) next.append('only', v)
        return next
      },
      { replace: true },
    )
  return [display, set]
}

/** The display the wall shows: the one chosen, or the one before while the one chosen comes, as placeholder data. */
export function useShownDisplay(display: WallDisplay, placeholder: boolean): WallDisplay {
  const [shown, setShown] = useState(display)
  if (!placeholder && displayKey(shown) !== displayKey(display)) setShown(display)
  return placeholder ? shown : display
}
