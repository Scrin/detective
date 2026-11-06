import type { Detail, Feedback, Finding, Settings, Status } from './types'

/** An API response that wasn't a success, with the server's own explanation. */
export class ApiError extends Error {
  readonly status: number

  constructor(status: number, message: string) {
    super(message)
    this.name = 'ApiError'
    this.status = status
  }
}

async function request(path: string, init?: RequestInit): Promise<Response> {
  const res = await fetch(path, { ...init, headers: { Accept: 'application/json', ...init?.headers } })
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
  settings: () => get<Settings>('/api/settings'),
  status: () => get<Status>('/api/status'),
  feedback: async (id: string, feedback: Feedback, note: string) => {
    await request(`/api/findings/${encodeURIComponent(id)}/feedback`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ feedback, note }),
    })
  },
}
