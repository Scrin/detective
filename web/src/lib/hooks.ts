import { useEffect, useRef, useState } from 'react'
import { useSettings } from '../api/queries'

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
