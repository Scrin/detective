import { Link, NavLink, Outlet, useMatch } from 'react-router'
import { useSettings } from '../api/queries'

function Logo() {
  return (
    <svg viewBox="0 0 32 32" className="size-5" aria-hidden>
      <defs>
        <linearGradient id="logo" x1="0" y1="0" x2="1" y2="1">
          <stop offset="0" stopColor="#818cf8" />
          <stop offset="1" stopColor="#a78bfa" />
        </linearGradient>
      </defs>
      <circle cx="13.5" cy="13.5" r="8.5" fill="none" stroke="url(#logo)" strokeWidth="3.5" />
      <path d="M20 20l7.5 7.5" stroke="url(#logo)" strokeWidth="4" strokeLinecap="round" />
    </svg>
  )
}

const navLink = ({ isActive }: { isActive: boolean }) =>
  `relative px-1 py-3.5 text-sm whitespace-nowrap transition-colors ${
    isActive
      ? 'text-zinc-50 after:absolute after:inset-x-0 after:bottom-0 after:h-0.5 after:rounded-full after:bg-gradient-to-r after:from-indigo-400 after:to-violet-400'
      : 'text-zinc-400 hover:text-zinc-200'
  }`

export default function Layout() {
  const settings = useSettings()
  // The findings list is the root, so a NavLink to it can't also match a finding's page under /findings: Findings
  // is current on both, as Candidates is on its list and its pages.
  const list = useMatch({ path: '/', end: true })
  const finding = useMatch('/findings/*')
  const atFindings = !!(list || finding)
  return (
    <div className="min-h-screen">
      <div className="h-0.5 bg-gradient-to-r from-indigo-500 via-violet-500 to-indigo-500" />
      <header className="sticky top-0 z-10 border-b border-zinc-800 bg-zinc-950/85 backdrop-blur">
        {/* On a phone the navigation takes a row of its own under the name, so nothing runs off the screen. */}
        <div className="mx-auto flex max-w-[1600px] flex-wrap items-center gap-x-6 px-4 sm:flex-nowrap sm:px-6">
          <NavLink to="/" className="flex items-center gap-2 py-2.5 font-semibold tracking-tight text-zinc-50 sm:py-0">
            <Logo />
            Detective
          </NavLink>
          <nav className="order-last flex w-full gap-4 overflow-x-auto sm:order-none sm:w-auto sm:gap-5">
            <Link to="/" className={navLink({ isActive: atFindings })} aria-current={atFindings ? 'page' : undefined}>
              Findings
            </Link>
            <NavLink to="/candidates" className={navLink}>
              Candidates
            </NavLink>
            <NavLink to="/overview" className={navLink}>
              Overview
            </NavLink>
            <NavLink to="/rules" className={navLink}>
              Rules
            </NavLink>
            <NavLink to="/status" className={navLink}>
              Status
            </NavLink>
            {settings.data?.metricml && (
              <NavLink
                to="/metricml"
                className={navLink}
                title="The learned models of every series, and their live displays"
              >
                Metric ML
              </NavLink>
            )}
          </nav>
          <div className="ml-auto flex items-center gap-3 text-xs text-zinc-500">
            {settings.data?.shadow && (
              <Link
                to="/overview"
                className="rounded-full px-2 py-0.5 font-medium text-violet-300 ring-1 ring-violet-500/40 ring-inset hover:bg-violet-500/10"
                title="Findings are stored and annotated, but not sent to Alertmanager. The Overview shows how many would notify."
              >
                Shadow mode
              </Link>
            )}
            {settings.data && (
              <Link to="/status" className="hidden font-mono hover:text-zinc-300 md:inline" title="Detective's status">
                {settings.data.version}
              </Link>
            )}
          </div>
        </div>
      </header>
      <main className="mx-auto max-w-[1600px] px-4 py-5 sm:px-6">
        <Outlet />
      </main>
      <footer className="mx-auto max-w-[1600px] px-4 pb-6 text-xs text-zinc-600 sm:px-6">
        Detective is free software under the{' '}
        <a
          href="https://www.gnu.org/licenses/gpl-3.0.html"
          target="_blank"
          rel="noreferrer"
          className="hover:text-zinc-400"
        >
          GNU General Public License, version 3 or later
        </a>
        {' · '}
        <a href="https://github.com/Scrin/detective" target="_blank" rel="noreferrer" className="hover:text-zinc-400">
          Source
        </a>
        {' · '}
        <a href="/third-party-notices.txt" className="hover:text-zinc-400">
          Third-party notices
        </a>
      </footer>
    </div>
  )
}
