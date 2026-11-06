import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { api } from './client'
import type { Feedback } from './types'

/** How far back the findings list reaches. */
export type Range = '24h' | '7d' | '30d'

const since: Record<Range, string> = { '24h': '24h', '7d': '168h', '30d': '720h' }

export const useFindings = (range: Range) =>
  useQuery({ queryKey: ['findings', range], queryFn: () => api.findings(since[range]), refetchInterval: 60_000 })

export const useFinding = (id: string) => useQuery({ queryKey: ['finding', id], queryFn: () => api.finding(id) })

export const useSettings = () => useQuery({ queryKey: ['settings'], queryFn: api.settings, staleTime: Infinity })

export const useStatus = () => useQuery({ queryKey: ['status'], queryFn: api.status, refetchInterval: 15_000 })

export function useGiveFeedback(id: string) {
  const client = useQueryClient()
  return useMutation({
    mutationFn: ({ feedback, note }: { feedback: Feedback; note: string }) => api.feedback(id, feedback, note),
    onSuccess: () =>
      Promise.all([
        client.invalidateQueries({ queryKey: ['findings'] }),
        client.invalidateQueries({ queryKey: ['finding', id] }),
      ]),
  })
}
