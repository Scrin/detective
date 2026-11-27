import { keepPreviousData, useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { useStreamState, type WallData } from './stream'
import { useRef } from 'react'
import { api } from './client'
import type { Feedback, JuryPin, LogLevels, WallLayout } from './types'

/** How far back a list reaches. */
export type Range = '24h' | '7d' | '30d'

const since: Record<Range, string> = { '24h': '24h', '7d': '168h', '30d': '720h' }

/** How many rows a list shows at first, and how many more each "Show more" adds. */
export const pageRows = 200

/** The ranges a list offers, with their labels. */
export const ranges: { value: Range; label: string }[] = [
  { value: '24h', label: '24 h' },
  { value: '7d', label: '7 d' },
  { value: '30d', label: '30 d' },
]

export const useFindings = (range: Range) =>
  useQuery({ queryKey: ['findings', range], queryFn: () => api.findings(since[range]), refetchInterval: 60_000 })

/** The overview of a period, given as the API's query string, such as since=720h&prompt=triage/9. */
export const useOverview = (query: string) =>
  useQuery({
    queryKey: ['overview', query],
    queryFn: () => api.overview(query),
    refetchInterval: 60_000,
    // Another period keeps showing the one before until it arrives, rather than a loading page.
    placeholderData: keepPreviousData,
  })

export const useFinding = (id: string) => useQuery({ queryKey: ['finding', id], queryFn: () => api.finding(id) })

export const useCandidates = (range: Range) =>
  useQuery({ queryKey: ['candidates', range], queryFn: () => api.candidates(since[range]), refetchInterval: 60_000 })

export const useCandidate = (id: string) =>
  useQuery({ queryKey: ['candidate', id], queryFn: () => api.candidate(id), refetchInterval: 60_000 })

export const useSettings = () => useQuery({ queryKey: ['settings'], queryFn: api.settings, staleTime: Infinity })

export const useStatus = () => useQuery({ queryKey: ['status'], queryFn: api.status, refetchInterval: 15_000 })

export const useStore = () => useQuery({ queryKey: ['store'], queryFn: api.store, refetchInterval: 60_000 })

export const useRules = () => useQuery({ queryKey: ['rules'], queryFn: api.rules, refetchInterval: 60_000 })

/** The displays come by the server's event stream (useDisplayStream) as the models change; where it can't get
 * through, they're polled every few seconds instead. */
const displayEvery = 5_000

/** The wall's newest frame, always with its layout: the layout is asked for only when it changes, and kept. */
export function useWall() {
  const layout = useRef<WallLayout | undefined>(undefined)
  const streamed = useStreamState().wall
  return useQuery({
    queryKey: ['wall'],
    queryFn: async (): Promise<WallData> => {
      const v = await api.wall(layout.current?.version)
      if (v.layout) layout.current = v.layout
      return { layout: layout.current, frame: v.frame }
    },
    refetchInterval: streamed ? false : displayEvery,
    retry: false,
  })
}

/** The learned models at a glance, as often as they take a minute's samples. */
export const useMetricML = () =>
  useQuery({
    queryKey: ['metricml'],
    queryFn: api.metricml,
    refetchInterval: 30_000,
    placeholderData: keepPreviousData,
    retry: false,
  })

export const useMetricMLSeries = (key: string) =>
  useQuery({
    queryKey: ['metricml-series', key],
    queryFn: () => api.metricmlSeries(key),
    refetchInterval: 30_000,
    retry: false,
  })

/** The series at a pixel of the wall's layout version, once both are given: a pixel is the same series for as long
 * as the layout lasts, so the answer is kept. */
export function usePixel(layout?: number, pixel?: number) {
  return useQuery({
    queryKey: ['pixel', layout, pixel],
    queryFn: () => api.pixel(layout!, pixel!),
    enabled: layout !== undefined && pixel !== undefined && pixel >= 0,
    staleTime: 5 * 60_000,
    retry: false,
  })
}

export function useJury(pin?: JuryPin) {
  const streamed = useStreamState().jury
  return useQuery({
    // The pin is the series clicked; its key, once known, follows the same series, so it isn't part of the query's.
    queryKey: ['jury', pin?.layout, pin?.pixel],
    queryFn: () => api.jury(pin),
    refetchInterval: streamed ? false : displayEvery,
    placeholderData: keepPreviousData,
    retry: false,
  })
}

export const useLogLevels = () => useQuery({ queryKey: ['log'], queryFn: api.log, refetchInterval: 30_000 })

export function useChangeLogLevels() {
  const client = useQueryClient()
  const onSuccess = () => client.invalidateQueries({ queryKey: ['log'] })
  return {
    set: useMutation({ mutationFn: (l: LogLevels) => api.setLog(l), onSuccess }),
    reset: useMutation({ mutationFn: api.resetLog, onSuccess }),
  }
}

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
