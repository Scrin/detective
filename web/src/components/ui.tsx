import type { ReactNode } from 'react'
import { ApiError } from '../api/client'

/** A titled block of the page. */
export function Panel({
  title,
  aside,
  children,
  className = '',
}: {
  title?: ReactNode
  aside?: ReactNode
  children: ReactNode
  className?: string
}) {
  return (
    <section className={`rounded-lg border border-zinc-800 bg-zinc-900/60 ${className}`}>
      {title && (
        <header className="flex items-center justify-between gap-3 border-b border-zinc-800 px-4 py-2">
          <h2 className="text-xs font-semibold tracking-wide text-zinc-400 uppercase">{title}</h2>
          {aside}
        </header>
      )}
      <div className="px-4 py-3">{children}</div>
    </section>
  )
}

export function Kbd({ children }: { children: ReactNode }) {
  return (
    <kbd className="rounded border border-zinc-700 bg-zinc-800 px-1 font-mono text-[11px] leading-4 text-zinc-300">
      {children}
    </kbd>
  )
}

export function Loading({ what }: { what: string }) {
  return (
    <div className="flex items-center gap-2 py-10 text-zinc-500">
      <span className="size-2 animate-pulse rounded-full bg-violet-400" />
      Loading {what}…
    </div>
  )
}

/** What failed and what to do about it, in the server's own words where it gave some. */
export function ErrorBox({ error, what }: { error: unknown; what: string }) {
  let hint = 'Check that Detective is running and reachable.'
  if (error instanceof ApiError && (error.status === 401 || error.status === 403)) {
    hint = 'The server wants credentials: reload the page to sign in again.'
  } else if (error instanceof ApiError && error.status === 404) {
    hint = 'It may have been removed, or the link is wrong.'
  }
  return (
    <div className="my-6 rounded-lg border border-red-500/30 bg-red-500/10 px-4 py-3 text-red-200">
      <p className="font-medium">Couldn’t load {what}.</p>
      <p className="mt-1 text-red-300/80">
        {error instanceof Error ? error.message : String(error)} {hint}
      </p>
    </div>
  )
}

/** A label=value pair, such as an entity label. */
export function Pair({ children }: { children: ReactNode }) {
  return (
    <span className="inline-block max-w-full truncate rounded bg-zinc-800/80 px-1.5 py-px font-mono text-xs text-zinc-300">
      {children}
    </span>
  )
}
