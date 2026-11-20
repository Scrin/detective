import { afterEach, describe, expect, it, vi } from 'vitest'
import { fixtures } from '../test/render'
import { api } from './client'

describe('api.findings', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('follows each page’s Link to the next, and stops at the page without one', async () => {
    const [first, second] = fixtures.findings
    const urls: string[] = []
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string) => {
        urls.push(url)
        if (url.includes('after=')) return Response.json([second])
        return Response.json([first], {
          headers: { Link: '</api/findings?after=abc&since=168h>; rel="next"' },
        })
      }),
    )
    const all = await api.findings('168h')
    expect(all.map((f) => f.id)).toEqual([first?.id, second?.id])
    expect(urls).toEqual(['/api/findings?since=168h', '/api/findings?after=abc&since=168h'])
  })
})
