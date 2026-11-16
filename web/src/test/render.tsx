import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render } from '@testing-library/react'
import { createMemoryRouter, RouterProvider } from 'react-router'
import { vi } from 'vitest'
import type {
  CandidateDetail,
  CandidateItem,
  Detail,
  Finding,
  LogState,
  Overview,
  Settings,
  Status,
} from '../api/types'
import { routes } from '../router'
// Real API responses, written by the Go tests (go test ./internal/webapi -update).
import candidate from '../../../internal/webapi/testdata/candidate.json'
import candidates from '../../../internal/webapi/testdata/candidates.json'
import detail from '../../../internal/webapi/testdata/finding.json'
import findings from '../../../internal/webapi/testdata/findings.json'
import log from '../../../internal/webapi/testdata/log.json'
import overview from '../../../internal/webapi/testdata/overview.json'
import settings from '../../../internal/webapi/testdata/settings.json'

export const fixtures = {
  findings: findings as unknown as Finding[],
  detail: detail as unknown as Detail,
  candidates: candidates as unknown as CandidateItem[],
  candidate: candidate as unknown as CandidateDetail,
  settings: settings as unknown as Settings,
  log: log as unknown as LogState,
  overview: overview as unknown as Overview,
  // The runner's status has no golden file: this is its shape while running.
  status: {
    version: 'edge (0123456789ab)',
    started: '2026-11-06T09:00:00Z',
    phase: 'running',
    interval: '1m0s',
    last_evaluation: '2026-11-06T12:34:00Z',
    signals: ['node_cpu', 'span_latency'],
    templates: 2551,
    unclassified_templates: 0,
    active_signals: 1,
    open_candidates: 1,
    annotations: 'on',
  } satisfies Status,
}

export interface Call {
  url: string
  init?: RequestInit
}

/** Answers the UI's API requests with the fixtures, or the responses given instead, and records them. */
export function mockApi(
  instead: { detail?: Detail; settings?: Settings; candidate?: CandidateDetail; status?: Status } = {},
): Call[] {
  const calls: Call[] = []
  const short = fixtures.detail.finding.short_id
  const bodies: Record<string, unknown> = {
    '/api/findings': fixtures.findings,
    [`/api/findings/${short}`]: instead.detail ?? fixtures.detail,
    '/api/settings': instead.settings ?? fixtures.settings,
    '/api/candidates': fixtures.candidates,
    [`/api/candidates/${fixtures.candidate.short_id}`]: instead.candidate ?? fixtures.candidate,
    '/api/log': fixtures.log,
    '/api/overview': fixtures.overview,
    '/api/status': instead.status ?? fixtures.status,
  }
  vi.stubGlobal(
    'fetch',
    vi.fn(async (url: string, init?: RequestInit) => {
      calls.push({ url, init })
      if (init?.method === 'POST') return new Response(null, { status: 204 })
      if (init?.method === 'PUT' || init?.method === 'DELETE') return Response.json(fixtures.log)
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
