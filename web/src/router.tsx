import { createBrowserRouter } from 'react-router'
import Layout from './components/Layout'
import CandidatePage from './pages/CandidatePage'
import CandidatesPage from './pages/CandidatesPage'
import FindingPage from './pages/FindingPage'
import FindingsPage from './pages/FindingsPage'
import MetricMLPage from './pages/MetricMLPage'
import MetricMLSeriesPage from './pages/MetricMLSeriesPage'
import NotFoundPage from './pages/NotFoundPage'
import OverviewPage from './pages/OverviewPage'
import RulesPage from './pages/RulesPage'
import ShowcasePage from './pages/ShowcasePage'
import StatusPage from './pages/StatusPage'

export const routes = [
  // Full screen, without the app's header: for a TV or a spare tab.
  { path: '/showcase', element: <ShowcasePage /> },
  {
    path: '/',
    element: <Layout />,
    children: [
      { index: true, element: <FindingsPage /> },
      { path: 'findings/:id', element: <FindingPage /> },
      { path: 'candidates', element: <CandidatesPage /> },
      { path: 'candidates/:id', element: <CandidatePage /> },
      { path: 'overview', element: <OverviewPage /> },
      { path: 'rules', element: <RulesPage /> },
      { path: 'status', element: <StatusPage /> },
      { path: 'metricml', element: <MetricMLPage /> },
      { path: 'metricml/series', element: <MetricMLSeriesPage /> },
      { path: '*', element: <NotFoundPage /> },
    ],
  },
]

export const router = createBrowserRouter(routes)
