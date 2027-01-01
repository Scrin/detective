import { useState } from 'react'
import { Link, useNavigate, useParams } from 'react-router'
import { useCandidate, useSettings } from '../api/queries'
import type { CandidateDetail, Finding, TriageState } from '../api/types'
import { FeedbackBadge, NotifyMark, SeverityBadge, TriageMark } from '../components/badges'
import { OrdinaryBurst } from '../components/OrdinaryBurst'
import { Signals } from '../components/Signals'
import { Timeline } from '../components/Timeline'
import { ErrorBox, GrafanaLink, Loading, Pair, Panel, grafanaTitle } from '../components/ui'
import { entityPairs, formatDay, formatDuration, formatFull, formatRange } from '../lib/format'
import { useHotkeys, useNow, useTimezone, useTitle } from '../lib/hooks'

export default function CandidatePage() {
  const { id = '' } = useParams()
  const detail = useCandidate(id)
  const navigate = useNavigate()
  useHotkeys({ Escape: () => navigate('/candidates') })
  useTitle(detail.data?.candidate.title ?? 'Candidate')

  if (detail.isPending) return <Loading what="the candidate" />
  if (detail.isError) return <ErrorBox error={detail.error} what={`candidate ${id}`} />
  return <CandidateView detail={detail.data} />
}

/** Why a candidate has no finding, and what happens next. */
const noFinding: Record<Exclude<TriageState, 'done'>, string> = {
  waiting:
    'Not triaged yet. Detective triages a candidate a few minutes after it starts, so that related signals can join it, and retries for 6 hours while the LLM can’t be reached.',
  missed:
    'Never triaged: it’s older than the 6 hours Detective tries for, and has no finding. Detective probably wasn’t running then.',
  off: 'Not triaged: Detective has no LLM configured. The signals below are what detection found.',
  suppressed:
    'Not triaged: a suppression rule holds it back. If a signal no rule matches joins it, it’s triaged as usual.',
}

function CandidateView({ detail }: { detail: CandidateDetail }) {
  const c = detail.candidate
  const tz = useTimezone()
  const now = useNow()
  const settings = useSettings()
  const end = c.end ? new Date(c.end).getTime() : now

  return (
    // Labels, IDs and fingerprints run long without spaces: they wrap anywhere rather than widen the page.
    <div className="[overflow-wrap:anywhere]">
      <div className="mb-4 text-sm">
        <Link to="/candidates" className="text-zinc-400 hover:text-zinc-200">
          ← Candidates
        </Link>
      </div>

      <header className="mb-5">
        <p className="mb-1 font-mono text-xs text-zinc-500">
          {detail.short_id} · {c.fingerprint}
        </p>
        <h1 className="text-xl leading-snug font-semibold text-zinc-50">{c.title}</h1>
        <div className="mt-2 flex flex-wrap items-center gap-2">
          {c.critical && <SeverityBadge severity="critical" />}
          <TriageMark triage={detail.triage} finding={detail.finding} suppressed={c.suppressed} />
          <span className="text-zinc-600">·</span>
          <span
            className="text-zinc-400"
            title={`${formatFull(c.start, tz)}${c.end ? ` – ${formatFull(c.end, tz)}` : ''}`}
          >
            {formatRange(c.start, c.end, tz)} (
            {c.end
              ? formatDuration(end - new Date(c.start).getTime())
              : `${formatDuration(end - new Date(c.start).getTime())} so far`}
            )
          </span>
          {entityPairs(detail.entity).length > 0 && <span className="text-zinc-600">·</span>}
          {entityPairs(detail.entity).map((p) => (
            <Pair key={p}>{p}</Pair>
          ))}
        </div>
      </header>

      <div className="grid grid-cols-1 gap-5 lg:grid-cols-[minmax(0,1fr)_22rem]">
        <div className="min-w-0 space-y-5">
          <Panel title="Triage">
            {c.suppressed && (
              <p className="mb-3 rounded-md bg-zinc-800/60 px-3 py-2 text-sm text-zinc-300">
                The suppression rule <span className="font-mono text-zinc-100">{c.suppressed.rule}</span>{' '}
                {c.suppressed.action === 'quiet'
                  ? 'quiets it: it’s judged, but never notifies.'
                  : 'keeps it from triage.'}{' '}
                Its reason: <span className="text-zinc-100">{c.suppressed.reason}</span>
              </p>
            )}
            {c.sealed && (
              <p className="mb-3 rounded-md bg-zinc-800/60 px-3 py-2 text-sm text-zinc-300">
                Sealed: its finding has had all the judgements it gets, so a signal that would join it now opens a
                candidate of its own, which is judged. Only its own signals still come back to it, such as after a
                restart.
              </p>
            )}
            {detail.finding ? (
              <FindingCard finding={detail.finding} shadow={settings.data?.shadow ?? true} />
            ) : (
              <p className="text-zinc-300">
                {noFinding[detail.triage as Exclude<TriageState, 'done'>] ?? noFinding.missed}
              </p>
            )}
          </Panel>
          <Panel title="Timeline">
            <Timeline
              candidate={c}
              marks={detail.finding?.judged_at ? [{ at: detail.finding.judged_at, label: 'verdict' }] : []}
              now={now}
              tz={tz}
            />
          </Panel>
          <Signals
            candidate={c}
            finding={detail.finding}
            links={detail.links?.signals}
            where={grafanaTitle(settings.data?.grafana)}
            tz={tz}
          />
          <RawJSON detail={detail} />
        </div>

        <aside className="space-y-5 lg:sticky lg:top-16 lg:self-start">
          <Panel title="Facts">
            <dl className="grid grid-cols-[6.5rem_1fr] gap-x-3 gap-y-1.5 text-xs">
              <dt className="text-zinc-500">Started</dt>
              <dd className="text-zinc-300">{formatFull(c.start, tz)}</dd>
              <dt className="text-zinc-500">Ended</dt>
              <dd className="text-zinc-300">{c.end ? formatFull(c.end, tz) : 'open'}</dd>
              <dt className="text-zinc-500">Last active</dt>
              <dd className="text-zinc-300">{formatFull(c.last_active, tz)}</dd>
              <dt className="text-zinc-500">Signals</dt>
              <dd className="text-zinc-300">{c.signals.length}</dd>
              {detail.finding?.trace_id && (
                <>
                  <dt className="text-zinc-500">Trace</dt>
                  <dd className="text-zinc-300">
                    <span className="font-mono break-all">{detail.finding.trace_id}</span>
                    {detail.links?.trace && (
                      <span className="mt-0.5 block">
                        <GrafanaLink href={detail.links.trace} title={grafanaTitle(settings.data?.grafana)}>
                          Trace in Grafana
                        </GrafanaLink>
                      </span>
                    )}
                  </dd>
                </>
              )}
            </dl>
          </Panel>
          {c.recurrence && c.recurrence.length > 0 && (
            <Panel title="Recurs">
              <p className="text-xs text-zinc-400">Seen at about this time on</p>
              <p className="mt-1 text-zinc-300">{c.recurrence.map((d) => formatDay(d, tz)).join(', ')}</p>
            </Panel>
          )}
          <OrdinaryBurst candidate={c} tz={tz} />
        </aside>
      </div>
    </div>
  )
}

/** The candidate's finding, linked: its verdict, title and summary, whether it would notify, and its feedback. */
function FindingCard({ finding: f, shadow }: { finding: Finding; shadow: boolean }) {
  return (
    <Link to={`/findings/${f.short_id}`} className="group block">
      <span className="flex flex-wrap items-center gap-1.5">
        <TriageMark triage="done" finding={f} />
        <NotifyMark notified={f.notified} wouldNotify={f.would_notify} shadow={shadow} suppressed={f.suppressed} />
        {f.feedback && <FeedbackBadge feedback={f.feedback} />}
      </span>
      <span className="mt-1.5 block font-medium text-zinc-100 group-hover:text-white group-hover:underline">
        {f.verdict.title}
      </span>
      <span className="mt-0.5 block text-zinc-400">{f.verdict.summary}</span>
      <span className="mt-1.5 block text-xs text-indigo-300 group-hover:text-indigo-200">Open the finding →</span>
    </Link>
  )
}

function RawJSON({ detail }: { detail: CandidateDetail }) {
  const [open, setOpen] = useState(false)
  return (
    <details
      className="rounded-lg border border-zinc-800 bg-zinc-900/60"
      onToggle={(e) => setOpen(e.currentTarget.open)}
    >
      <summary className="cursor-pointer px-4 py-2 text-xs font-semibold tracking-wide text-zinc-500 uppercase hover:text-zinc-300">
        Raw JSON
      </summary>
      {open && (
        <pre className="max-h-[32rem] overflow-auto border-t border-zinc-800 px-4 py-3 font-mono text-xs text-zinc-400">
          {JSON.stringify(detail, null, 2)}
        </pre>
      )}
    </details>
  )
}
