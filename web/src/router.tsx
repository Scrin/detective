import { createBrowserRouter } from 'react-router'
import Layout from './components/Layout'
import CandidatePage from './pages/CandidatePage'
import CandidatesPage from './pages/CandidatesPage'
import FindingPage from './pages/FindingPage'
import FindingsPage from './pages/FindingsPage'
import NotFoundPage from './pages/NotFoundPage'
import OverviewPage from './pages/OverviewPage'
import StatusPage from './pages/StatusPage'

export const routes = [
  {
    path: '/',
    element: <Layout />,
    children: [
      { index: true, element: <FindingsPage /> },
      { path: 'findings/:id', element: <FindingPage /> },
      { path: 'candidates', element: <CandidatesPage /> },
      { path: 'candidates/:id', element: <CandidatePage /> },
      { path: 'overview', element: <OverviewPage /> },
      { path: 'status', element: <StatusPage /> },
      { path: '*', element: <NotFoundPage /> },
    ],
  },
]

export const router = createBrowserRouter(routes)
