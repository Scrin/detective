import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render } from '@testing-library/react'
import { createMemoryRouter, RouterProvider } from 'react-router'
import { vi } from 'vitest'
import type { Detail, Finding, Settings } from '../api/types'
import { routes } from '../router'
// Real API responses, written by the Go tests (go test ./internal/webapi -update).
import detail from '../../../internal/webapi/testdata/finding.json'
import findings from '../../../internal/webapi/testdata/findings.json'
import settings from '../../../internal/webapi/testdata/settings.json'

export const fixtures = {
  findings: findings as unknown as Finding[],
  detail: detail as unknown as Detail,
  settings: settings as unknown as Settings,
}

export interface Call {
  url: string
  init?: RequestInit
}

/** Answers the UI's API requests with the fixtures, and records them. */
export function mockApi(): Call[] {
  const calls: Call[] = []
  const short = fixtures.detail.finding.short_id
  const bodies: Record<string, unknown> = {
    '/api/findings': fixtures.findings,
    [`/api/findings/${short}`]: fixtures.detail,
    '/api/settings': fixtures.settings,
  }
  vi.stubGlobal(
    'fetch',
    vi.fn(async (url: string, init?: RequestInit) => {
      calls.push({ url, init })
      if (init?.method === 'POST') return new Response(null, { status: 204 })
      const body = bodies[url.split('?')[0] ?? '']
      return body ? Response.json(body) : new Response('no such finding', { status: 404 })
    }),
  )
  return calls
}

/** Renders the app at path, as the browser would. */
export function renderAt(path: string) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const router = createMemoryRouter(routes, { initialEntries: [path] })
  return render(
    <QueryClientProvider client={client}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  )
}
