import type {
  CandidateDetail,
  CandidateItem,
  Detail,
  Feedback,
  Finding,
  JuryPin,
  JuryView,
  LogLevels,
  LogState,
  MetricMLOverview,
  MetricMLSeries,
  Overview,
  PixelView,
  RulesReport,
  Settings,
  Status,
  StoreInfo,
  WallDisplay,
  WallView,
} from './types'

/** An API response that wasn't a success, with the server's own explanation. */
export class ApiError extends Error {
  readonly status: number

  constructor(status: number, message: string) {
    super(message)
    this.name = 'ApiError'
    this.status = status
  }
}

// The server logs where changes come from: this header tells the web UI's from other API clients.
const client = { Accept: 'application/json', 'X-Detective-Client': 'web-ui' }

async function request(path: string, init?: RequestInit): Promise<Response> {
  const res = await fetch(path, { ...init, headers: { ...client, ...init?.headers } })
  if (!res.ok) {
    const text = (await res.text()).trim()
    throw new ApiError(res.status, text || `${res.status} ${res.statusText}`)
  }
  return res
}

/** Adds the display to a query: group, and only once for each group shown. */
export function displayParams(d: WallDisplay, q = new URLSearchParams()): URLSearchParams {
  if (d.group) q.set('group', d.group)
  for (const v of d.only ?? []) q.append('only', v)
  return q
}

/** A path with a query, without the ? when it's empty. */
const withQuery = (path: string, q: URLSearchParams) => {
  const s = q.toString()
  return s ? `${path}?${s}` : path
}

async function get<T>(path: string): Promise<T> {
  return (await request(path)).json() as Promise<T>
}

/** The most pages getAll follows, as a guard against a server that keeps linking. */
const maxPages = 100

/** A list the API sends a page at a time: each page links to the next in its Link header, and the last to none. */
async function getAll<T>(path: string): Promise<T[]> {
  const all: T[] = []
  let next: string | undefined = path
  for (let page = 0; next && page < maxPages; page++) {
    const res = await request(next)
    all.push(...((await res.json()) as T[]))
    next = /<([^>]+)>\s*;\s*rel="next"/.exec(res.headers.get('Link') ?? '')?.[1]
  }
  return all
}

export const api = {
  findings: (since: string) => getAll<Finding>(`/api/findings?since=${encodeURIComponent(since)}`),
  finding: (id: string) => get<Detail>(`/api/findings/${encodeURIComponent(id)}`),
  candidates: (since: string) => get<CandidateItem[]>(`/api/candidates?since=${encodeURIComponent(since)}`),
  candidate: (id: string) => get<CandidateDetail>(`/api/candidates/${encodeURIComponent(id)}`),
  overview: (query: string) => get<Overview>(`/api/overview${query ? `?${query}` : ''}`),
  settings: () => get<Settings>('/api/settings'),
  status: () => get<Status>('/api/status'),
  store: () => get<StoreInfo>('/api/store'),
  rules: () => get<RulesReport>('/api/rules'),
  log: () => get<LogState>('/api/log'),
  metricml: () => get<MetricMLOverview>('/api/metricml'),
  metricmlSeries: (key: string) => get<MetricMLSeries>(`/api/metricml/series?key=${encodeURIComponent(key)}`),
  /** The display's wall: its frame, with its layout when layout (a version) isn't the current one. */
  wall: (display: WallDisplay, layout?: number) => {
    const q = new URLSearchParams()
    if (layout !== undefined) q.set('layout', String(layout))
    return get<WallView>(withQuery('/api/metricml/wall', displayParams(display, q)))
  },
  /** The series at a pixel of the display's layout, for its hover card. */
  pixel: (display: WallDisplay, layout: number, pixel: number) => {
    const q = new URLSearchParams({ layout: String(layout), pixel: String(pixel) })
    return get<PixelView>(withQuery('/api/metricml/pixel', displayParams(display, q)))
  },
  /** The jury on the series pinned, by its key when it's known, or the one the display's autopilot picks without a
   * pin. */
  jury: (display: WallDisplay, pin?: JuryPin) => {
    const q = new URLSearchParams()
    if (pin?.key) q.set('key', pin.key)
    if (pin) {
      q.set('layout', String(pin.layout))
      q.set('pixel', String(pin.pixel))
    }
    return get<JuryView>(withQuery('/api/metricml/jury', displayParams(display, q)))
  },
  setLog: async (levels: LogLevels) =>
    (
      await request('/api/log', {
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(levels),
      })
    ).json() as Promise<LogState>,
  resetLog: async () => (await request('/api/log', { method: 'DELETE' })).json() as Promise<LogState>,
  feedback: async (id: string, feedback: Feedback, note: string) => {
    await request(`/api/findings/${encodeURIComponent(id)}/feedback`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ feedback, note }),
    })
  },
}
