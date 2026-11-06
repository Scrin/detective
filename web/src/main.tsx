import { StrictMode } from 'react'
import { createRoot } from 'react-dom/client'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { RouterProvider } from 'react-router/dom'
import { ApiError } from './api/client'
import { router } from './router'
import './index.css'

// A 4xx won't change by asking again; anything else gets one retry.
const retry = (failures: number, error: Error) => !(error instanceof ApiError && error.status < 500) && failures < 1

const queryClient = new QueryClient({
  defaultOptions: { queries: { staleTime: 10_000, retry, refetchOnWindowFocus: true } },
})

createRoot(document.getElementById('root')!).render(
  <StrictMode>
    <QueryClientProvider client={queryClient}>
      <RouterProvider router={router} />
    </QueryClientProvider>
  </StrictMode>,
)
