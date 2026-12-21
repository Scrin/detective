import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { render } from '@testing-library/react'
import { createMemoryRouter, RouterProvider } from 'react-router'
import { vi } from 'vitest'
import type {
  CandidateDetail,
  CandidateItem,
  Detail,
  Finding,
  JuryView,
  LogState,
  MetricMLOverview,
  MetricMLSeries,
  Overview,
  PixelView,
  RulesReport,
  Settings,
  Status,
  StoreInfo,
  WallView,
} from '../api/types'
import { routes } from '../router'
// Real API responses, written by the Go tests (go test ./internal/webapi -update).
import candidate from '../../../internal/webapi/testdata/candidate.json'
import candidates from '../../../internal/webapi/testdata/candidates.json'
import detail from '../../../internal/webapi/testdata/finding.json'
import detailAlert from '../../../internal/webapi/testdata/finding-alert.json'
import findings from '../../../internal/webapi/testdata/findings.json'
import log from '../../../internal/webapi/testdata/log.json'
import jury from '../../../internal/webapi/testdata/metricml-jury.json'
import mlOverview from '../../../internal/webapi/testdata/metricml-overview.json'
import mlSeries from '../../../internal/webapi/testdata/metricml-series.json'
import pixel from '../../../internal/webapi/testdata/metricml-pixel.json'
import wall from '../../../internal/webapi/testdata/metricml-wall.json'
import wallHost from '../../../internal/webapi/testdata/metricml-wall-host.json'
import overview from '../../../internal/webapi/testdata/overview.json'
import rules from '../../../internal/webapi/testdata/rules.json'
import settings from '../../../internal/webapi/testdata/settings.json'
import store from '../../../internal/webapi/testdata/store.json'

export const fixtures = {
  pixel: pixel as unknown as PixelView,
  findings: findings as unknown as Finding[],
  detail: detail as unknown as Detail,
  /** A finding whose candidate an alert joined, with the enrichment sent beside it. */
  detailAlert: detailAlert as unknown as Detail,
  candidates: candidates as unknown as CandidateItem[],
  candidate: candidate as unknown as CandidateDetail,
  settings: settings as unknown as Settings,
  log: log as unknown as LogState,
  overview: overview as unknown as Overview,
  store: store as unknown as StoreInfo,
  wall: wall as unknown as WallView,
  /** The wall grouped by host, showing one of the two. */
  wallHost: wallHost as unknown as WallView,
  jury: jury as unknown as JuryView,
  mlOverview: mlOverview as unknown as MetricMLOverview,
  mlSeries: mlSeries as unknown as MetricMLSeries,
  rules: rules as unknown as RulesReport,
  // The runner's status has no golden file: this is its shape while running.
  status: {
    version: 'edge (0123456789ab)',
    started: '2026-11-06T09:00:00Z',
    phase: 'running',
    interval: '1m0s',
    last_evaluation: '2026-11-06T12:34:00Z',
    signals: ['span_latency', 'container_stopped'],
    skipped: [{ name: 'kube_restarts', reason: 'no kube_pod_container_status_restarts_total series' }],
    templates: 2551,
    unclassified_templates: 0,
    active_signals: 1,
    open_candidates: 1,
    annotations: 'on',
    stats: {
      setup: {
        sources: [
          { name: 'prometheus', host: 'metrics.example.com' },
          { name: 'loki', host: 'grafana.example.com', via: 'grafana' },
        ],
        lag: '2m0s',
        model: 'example-model',
        classify_model: 'example-classifier',
        prompt: 'triage/2',
        min_severity: 'warning',
        max_per_day: 3,
      },
      start: { seconds: 20.3, restored: 2, read_whole: 0 },
      evaluation: {
        seconds: 1.4,
        ok: 210,
        failed: 2,
        read_errors: 3,
        queries: [
          { backend: 'loki', ok: 420, errors: 3 },
          { backend: 'prometheus', ok: 1890, errors: 0 },
        ],
      },
      signals: [
        {
          name: 'span_latency',
          detectors: ['deviation', 'shift'],
          source: 'metrics',
          series: 10,
          seconds: 0.04,
          active: 1,
        },
        { name: 'container_stopped', detectors: ['health'], source: 'metrics', series: 27, seconds: 0.02, active: 0 },
      ],
      scopes: [
        {
          name: 'web',
          lines: 18000,
          reads: 212,
          reads_failed: 1,
          truncated: 0,
          templates_created: 4,
          last_read: '2026-11-06T12:32:00Z',
          lag: 120,
        },
      ],
      templates: { known: 2551, waiting: 0, oldest_wait: 0, classified: { info: 40, error: 3 }, fell_back: 1 },
      triage: {
        waiting: 1,
        judging: 1,
        oldest: '2026-11-06T12:20:00Z',
        last: {
          at: '2026-11-06T12:30:00Z',
          seconds: 31,
          short_id: '868c954e',
          verdict: 'anomaly',
          severity: 'warning',
        },
        judgements: { anomaly: 1, expected: 4 },
      },
      llm: {
        purposes: [
          {
            purpose: 'classify',
            ok: 5,
            errors: 0,
            retries: 0,
            tokens: 4200,
            prompt_tokens: 3800,
            cached_tokens: 0,
            cost: 0.0004,
          },
          {
            purpose: 'triage',
            ok: 20,
            errors: 1,
            retries: 2,
            tokens: 96000,
            prompt_tokens: 92000,
            cached_tokens: 55200,
            cost: 0.0118,
          },
        ],
        errors: { rate_limited: 1 },
        pacing_wait: 2.5,
        paced: 25,
        currency: 'EUR',
        priced: true,
        unpriced: [],
      },
      delivery: {
        sent: 0,
        failed: 0,
        unsent: 0,
        last_day: 0,
        decisions: { shadow: 1, not_anomaly: 4 },
        alertmanagers: [],
        firing: [],
        annotations: 'on',
        annotations_written: { created: 6, updated: 9 },
        annotation_errors: 0,
      },
      logged: { INFO: 40, NOTICE: 2 },
      alerts: { firing: 2, enrichments: 1, enrichments_max: 50 },
      metricml: {
        started: '2026-11-06T09:00:05Z',
        restored: 15200,
        resumed: 15100,
        series: 15600,
        models: 263000,
        anomalous: 12,
        open: { join: 3, open: 1 },
        raised: { join: 40, open: 4, capped: 0, habitual: 2, join_only: 3, change: 1 },
        cap_per_day: 10,
        habitual_days: 4,
        habitual_families: 3,
        candidates: { alone: 2, led: 1, joined: 9 },
        seconds: 0.62,
        saved_at: '2026-11-06T12:30:00Z',
        saved: 31000,
        backfill: {
          waiting: 400,
          oldest: '2026-11-06T12:20:00Z',
          remaining_seconds: 1500,
          found: 1200,
          empty: 300,
          not_found: 30,
          failed: 0,
        },
      },
    },
  } satisfies Status,
}

export interface Call {
  url: string
  init?: RequestInit
}

/** Answers the UI's API requests with the fixtures, or the responses given instead, and records them. */
export function mockApi(
  instead: {
    detail?: Detail
    settings?: Settings
    candidate?: CandidateDetail
    status?: Status
    overview?: Overview
    findings?: Finding[]
    rules?: RulesReport
    /** The learned models' displays' answer instead, such as a 501 where they don't run. */
    displays?: Response
  } = {},
): Call[] {
  const calls: Call[] = []
  const short = fixtures.detail.finding.short_id
  const bodies: Record<string, unknown> = {
    '/api/findings': instead.findings ?? fixtures.findings,
    [`/api/findings/${short}`]: instead.detail ?? fixtures.detail,
    '/api/settings': instead.settings ?? fixtures.settings,
    '/api/candidates': fixtures.candidates,
    [`/api/candidates/${fixtures.candidate.short_id}`]: instead.candidate ?? fixtures.candidate,
    '/api/log': fixtures.log,
    '/api/overview': instead.overview ?? fixtures.overview,
    '/api/store': fixtures.store,
    '/api/status': instead.status ?? fixtures.status,
    '/api/metricml': fixtures.mlOverview,
    '/api/metricml/series': fixtures.mlSeries,
    '/api/metricml/wall': fixtures.wall,
    '/api/metricml/jury': fixtures.jury,
    '/api/rules': instead.rules ?? fixtures.rules,
  }
  vi.stubGlobal(
    'fetch',
    vi.fn(async (url: string, init?: RequestInit) => {
      calls.push({ url, init })
      if (init?.method === 'POST') return new Response(null, { status: 204 })
      if (init?.method === 'PUT' || init?.method === 'DELETE') return Response.json(fixtures.log)
      if (instead.displays && url.startsWith('/api/metricml/')) return instead.displays.clone()
      // The wall grouped by host is the fixture's, whichever hosts are asked for; one not grouped is the fixture's
      // every series in one group.
      if (url.startsWith('/api/metricml/wall?')) {
        const group = new URLSearchParams(url.split('?')[1]).get('group')
        if (group === 'host') return Response.json(fixtures.wallHost)
        if (group === '-') {
          const l = fixtures.wall.layout!
          const flat = {
            ...l,
            group_by: '',
            groups: [{ name: '', families: l.groups.flatMap((g) => g.families) }],
            values: [],
          }
          return Response.json({ ...fixtures.wall, layout: flat })
        }
      }
      // Any pixel asked for is the fixture's series, so a hover anywhere on the wall has a name.
      if (url.startsWith('/api/metricml/pixel?')) {
        const q = new URLSearchParams(url.split('?')[1])
        return Response.json({ ...fixtures.pixel, layout: Number(q.get('layout')), pixel: Number(q.get('pixel')) })
      }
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
