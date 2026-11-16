import type {
  CandidateDetail,
  CandidateItem,
  Detail,
  Feedback,
  Finding,
  LogLevels,
  LogState,
  Overview,
  Settings,
  Status,
  StoreInfo,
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

async function get<T>(path: string): Promise<T> {
  return (await request(path)).json() as Promise<T>
}

export const api = {
  findings: (since: string) => get<Finding[]>(`/api/findings?since=${encodeURIComponent(since)}`),
  finding: (id: string) => get<Detail>(`/api/findings/${encodeURIComponent(id)}`),
  candidates: (since: string) => get<CandidateItem[]>(`/api/candidates?since=${encodeURIComponent(since)}`),
  candidate: (id: string) => get<CandidateDetail>(`/api/candidates/${encodeURIComponent(id)}`),
  overview: (query: string) => get<Overview>(`/api/overview${query ? `?${query}` : ''}`),
  settings: () => get<Settings>('/api/settings'),
  status: () => get<Status>('/api/status'),
  store: () => get<StoreInfo>('/api/store'),
  log: () => get<LogState>('/api/log'),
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
