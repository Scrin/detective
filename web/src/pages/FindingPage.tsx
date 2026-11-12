import { useMemo, useState } from 'react'
import { Link, useNavigate, useParams } from 'react-router'
import { useFinding, useFindings, useGiveFeedback, useSettings } from '../api/queries'
import type {
  Candidate,
  Case,
  Detail,
  Evidence,
  Feedback,
  Finding,
  Link as GrafanaLinkData,
  Message,
} from '../api/types'
import {
  ConfidenceMeter,
  FeedbackBadge,
  NotifyMark,
  SeverityBadge,
  VerdictBadge,
  feedbackLabels,
} from '../components/badges'
import { ErrorBox, GrafanaLink, Kbd, Loading, Pair, Panel, grafanaTitle } from '../components/ui'
import {
  entityPairs,
  formatAgo,
  formatCount,
  formatDay,
  formatDuration,
  formatFull,
  formatNumber,
  formatRange,
  formatShort,
} from '../lib/format'
import { useHotkeys, useNow, useTimezone } from '../lib/hooks'

export default function FindingPage() {
  const { id = '' } = useParams()
  const detail = useFinding(id)
  // The next finding to review: the next older one without feedback, else the newest.
  const list = useFindings('30d')
  const navigate = useNavigate()
  const next = useMemo(() => {
    const unreviewed = (list.data ?? []).filter((f) => !f.feedback && f.short_id !== id)
    const start = detail.data?.finding.start ?? ''
    return unreviewed.find((f) => f.start < start) ?? unreviewed[0]
  }, [list.data, id, detail.data])
  const goNext = () => navigate(next ? `/findings/${next.short_id}` : '/')

  useHotkeys({ n: goNext, Escape: () => navigate('/') })

  if (detail.isPending) return <Loading what="the finding" />
  if (detail.isError) return <ErrorBox error={detail.error} what={`finding ${id}`} />
  return <FindingView key={id} detail={detail.data} next={next} goNext={goNext} />
}

function FindingView({ detail, next, goNext }: { detail: Detail; next?: Finding; goNext: () => void }) {
  const f = detail.finding
  const cs = detail.case
  const tz = useTimezone()
  const now = useNow()
  const settings = useSettings()
  const [openEvidence, setOpenEvidence] = useState<Set<string>>(() => new Set())
  const showEvidence = (eid: string) => {
    setOpenEvidence((prev) => new Set(prev).add(eid))
    requestAnimationFrame(() =>
      document.getElementById(`evidence-${eid}`)?.scrollIntoView({ behavior: 'smooth', block: 'center' }),
    )
  }
  const v = cs?.verdict ?? f.verdict
  const end = f.end ? new Date(f.end).getTime() : now

  return (
    <div>
      <div className="mb-4 flex items-center justify-between text-sm">
        <Link to="/" className="text-zinc-400 hover:text-zinc-200">
          ← Findings
        </Link>
        <button onClick={goNext} className="inline-flex items-center gap-2 text-zinc-400 hover:text-zinc-200">
          {next ? 'Next unreviewed' : 'Back to the list'} <Kbd>n</Kbd>
        </button>
      </div>

      <header className="mb-5">
        <p className="mb-1 font-mono text-xs text-zinc-500">
          {f.short_id} · {f.fingerprint}
        </p>
        <h1 className="text-xl leading-snug font-semibold text-zinc-50">{f.verdict.title}</h1>
        <div className="mt-2 flex flex-wrap items-center gap-2">
          <SeverityBadge severity={f.verdict.severity} />
          <VerdictBadge verdict={f.verdict.verdict} />
          <ConfidenceMeter confidence={f.verdict.confidence} />
          <NotifyMark notified={f.notified} wouldNotify={f.would_notify} shadow={settings.data?.shadow ?? true} />
          <span className="text-zinc-600">·</span>
          <span
            className="text-zinc-400"
            title={`${formatFull(f.start, tz)}${f.end ? ` – ${formatFull(f.end, tz)}` : ''}`}
          >
            {formatRange(f.start, f.end, tz)} (
            {f.end
              ? formatDuration(end - new Date(f.start).getTime())
              : `${formatDuration(end - new Date(f.start).getTime())} so far`}
            )
          </span>
          <span className="text-zinc-600">·</span>
          {entityPairs(f.entity).map((p) => (
            <Pair key={p}>{p}</Pair>
          ))}
        </div>
      </header>

      <div className="grid gap-5 lg:grid-cols-[minmax(0,1fr)_22rem]">
        <div className="min-w-0 space-y-5">
          <Panel title="Summary">
            <p className="text-[15px] leading-relaxed text-zinc-200">{v.summary}</p>
          </Panel>

          {(v.causes?.length ?? 0) > 0 && (
            <Panel title="Probable causes">
              <ol className="space-y-3">
                {v.causes!.map((c, i) => (
                  <li key={i} className="flex gap-3">
                    <span className="mt-0.5 flex size-5 shrink-0 items-center justify-center rounded-full bg-indigo-500/15 text-xs font-semibold text-indigo-300">
                      {i + 1}
                    </span>
                    <div className="min-w-0">
                      <p className="text-zinc-200">{c.text}</p>
                      <div className="mt-1 flex flex-wrap items-center gap-1.5">
                        {(c.evidence ?? []).map((eid) => (
                          <button
                            key={eid}
                            onClick={() => showEvidence(eid)}
                            className="rounded bg-zinc-800 px-1.5 py-px font-mono text-xs text-indigo-300 hover:bg-zinc-700 hover:text-indigo-200"
                            title="Show this evidence"
                          >
                            {eid}
                          </button>
                        ))}
                        {(c.quotes ?? []).map((q) => (
                          <span key={q} className="truncate font-mono text-xs text-zinc-500">
                            “{q}”
                          </span>
                        ))}
                      </div>
                    </div>
                  </li>
                ))}
              </ol>
            </Panel>
          )}

          {(v.next_checks?.length ?? 0) > 0 && (
            <Panel title="Next checks">
              <ul className="list-disc space-y-1 pl-5 text-zinc-300 marker:text-violet-400">
                {v.next_checks!.map((n) => (
                  <li key={n}>{n}</li>
                ))}
              </ul>
            </Panel>
          )}

          {(f.problems?.length ?? 0) > 0 && (
            <section className="rounded-lg border border-amber-500/25 bg-amber-500/5 px-4 py-3">
              <h2 className="text-xs font-semibold tracking-wide text-amber-300/90 uppercase">
                What the verifier changed
              </h2>
              <ul className="mt-1.5 space-y-1 text-zinc-300">
                {f.problems!.map((p) => (
                  <li key={p}>{p}</li>
                ))}
              </ul>
            </section>
          )}

          {detail.candidate && (
            <Signals
              candidate={detail.candidate}
              links={detail.links?.signals}
              where={grafanaTitle(settings.data?.grafana)}
              tz={tz}
            />
          )}

          {cs?.pack && cs.pack.items.length > 0 && (
            <Panel title="Evidence" aside={<span className="text-xs text-zinc-500">as the LLM saw it, redacted</span>}>
              <div className="space-y-2">
                {cs.pack.items.map((e) => (
                  <EvidenceItem
                    key={e.id}
                    item={e}
                    open={openEvidence.has(e.id)}
                    toggle={() =>
                      setOpenEvidence((prev) => {
                        const nextOpen = new Set(prev)
                        if (nextOpen.has(e.id)) nextOpen.delete(e.id)
                        else nextOpen.add(e.id)
                        return nextOpen
                      })
                    }
                  />
                ))}
              </div>
            </Panel>
          )}

          {cs && <Investigation cs={cs} />}

          <RawJSON detail={detail} />
        </div>

        <aside className="space-y-5 lg:sticky lg:top-16 lg:self-start">
          <FeedbackPanel finding={f} tz={tz} onNext={goNext} hasNext={!!next} shadow={settings.data?.shadow ?? true} />
          <Panel title="Facts">
            <dl className="grid grid-cols-[6.5rem_1fr] gap-x-3 gap-y-1.5 text-xs">
              <dt className="text-zinc-500">Started</dt>
              <dd className="text-zinc-300">{formatFull(f.start, tz)}</dd>
              <dt className="text-zinc-500">Ended</dt>
              <dd className="text-zinc-300">{f.end ? formatFull(f.end, tz) : 'ongoing'}</dd>
              <dt className="text-zinc-500">Model</dt>
              <dd className="font-mono break-all text-zinc-300">{f.model || '—'}</dd>
              <dt className="text-zinc-500">Prompt</dt>
              <dd className="font-mono text-zinc-300">{f.prompt || '—'}</dd>
              {f.trace_id && (
                <>
                  <dt className="text-zinc-500">Trace</dt>
                  <dd className="text-zinc-300">
                    <span className="font-mono break-all">{f.trace_id}</span>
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
              {cs && (
                <>
                  <dt className="text-zinc-500">LLM</dt>
                  <dd className="text-zinc-300">
                    {cs.usage.Requests} requests, {cs.tool_calls} tool calls,{' '}
                    {formatCount(cs.usage.PromptTokens + cs.usage.CompletionTokens)} tokens
                  </dd>
                </>
              )}
            </dl>
          </Panel>
          {detail.candidate?.recurrence && detail.candidate.recurrence.length > 0 && (
            <Panel title="Recurs">
              <p className="text-xs text-zinc-400">Seen at about this time on</p>
              <p className="mt-1 text-zinc-300">
                {detail.candidate.recurrence.map((d) => formatDay(d, tz)).join(', ')}
              </p>
            </Panel>
          )}
          <Panel title="Earlier occurrences">
            {detail.past.length === 0 ? (
              <p className="text-xs text-zinc-500">None with the same fingerprint.</p>
            ) : (
              <ul className="space-y-2">
                {detail.past.map((p) => (
                  <li key={p.id}>
                    <Link to={`/findings/${p.short_id}`} className="group block">
                      <span className="flex flex-wrap items-center gap-1.5 text-xs text-zinc-500">
                        {formatShort(p.start, tz)} <VerdictBadge verdict={p.verdict.verdict} />
                        {p.feedback && <FeedbackBadge feedback={p.feedback} />}
                      </span>
                      <span className="block truncate text-zinc-300 group-hover:text-indigo-200">
                        {p.verdict.title}
                      </span>
                    </Link>
                  </li>
                ))}
              </ul>
            )}
          </Panel>
        </aside>
      </div>
    </div>
  )
}

const choices: { feedback: Feedback; key: string; style: string; active: string }[] = [
  {
    feedback: 'useful',
    key: '1',
    style: 'hover:bg-emerald-500/15 hover:text-emerald-200 hover:ring-emerald-500/40',
    active: 'bg-emerald-500/20 text-emerald-200 ring-emerald-400/60',
  },
  {
    feedback: 'noise',
    key: '2',
    style: 'hover:bg-zinc-700/50 hover:text-zinc-100 hover:ring-zinc-500',
    active: 'bg-zinc-600/40 text-zinc-100 ring-zinc-400',
  },
  {
    feedback: 'wrong-cause',
    key: '3',
    style: 'hover:bg-orange-500/15 hover:text-orange-200 hover:ring-orange-500/40',
    active: 'bg-orange-500/20 text-orange-200 ring-orange-400/60',
  },
]

/** What each label means, for the buttons' tooltips and the help. */
const meanings: Record<Feedback, string> = {
  useful: 'It deserved someone’s attention, whatever the verdict says.',
  noise: 'It didn’t deserve anyone’s attention.',
  'wrong-cause': 'Something real happened, but the explanation is wrong.',
}

/** Whether this finding needs a verdict, from whether it notifies people. */
function hint(f: Finding, shadow: boolean): string {
  if (f.notified)
    return 'This one was sent to Alertmanager. Give it a verdict: that’s how you tell whether notifications are worth it.'
  if (f.would_notify && shadow)
    return 'This one would have notified. Give it a verdict: that’s how you tell whether notifications would be worth it.'
  if (f.would_notify) return 'This one qualified for a notification, but the daily cap held it back. Give it a verdict.'
  return 'This one doesn’t notify. Mark it only if the verdict is wrong; a correct dismissal needs nothing.'
}

function FeedbackPanel({
  finding: f,
  tz,
  onNext,
  hasNext,
  shadow,
}: {
  finding: Finding
  tz: string
  onNext: () => void
  hasNext: boolean
  shadow: boolean
}) {
  const [note, setNote] = useState(f.feedback_note ?? '')
  const [help, setHelp] = useState(false)
  const give = useGiveFeedback(f.short_id)
  const send = (feedback: Feedback) => give.mutate({ feedback, note })
  useHotkeys(Object.fromEntries(choices.map((c) => [c.key, () => send(c.feedback)])))
  const noteChanged = !!f.feedback && note !== (f.feedback_note ?? '')

  return (
    <section className="rounded-lg border border-violet-500/25 bg-gradient-to-b from-violet-500/[0.07] to-zinc-900/60 p-4">
      <div className="flex items-baseline justify-between gap-2">
        <h2 className="text-xs font-semibold tracking-wide text-violet-300/90 uppercase">Your verdict</h2>
        <button
          onClick={() => setHelp(!help)}
          aria-expanded={help}
          className="text-xs text-indigo-300 hover:text-indigo-200"
        >
          {help ? 'Hide help' : 'Which one?'}
        </button>
      </div>
      <p className="mt-1.5 text-xs leading-relaxed text-zinc-400">{hint(f, shadow)}</p>
      {help && (
        <div className="mt-3 space-y-2 rounded-md bg-zinc-950/60 px-3 py-2.5 text-xs leading-relaxed text-zinc-400 ring-1 ring-zinc-800">
          <dl className="space-y-1">
            {choices.map((c) => (
              <div key={c.feedback}>
                <dt className="inline font-medium text-zinc-200">{feedbackLabels[c.feedback]}: </dt>
                <dd className="inline">{meanings[c.feedback]}</dd>
              </div>
            ))}
          </dl>
          <p>
            Give a verdict on every finding that notifies, or would. On the others, only when the verdict is wrong: a
            dismissed finding that deserved attention is <span className="text-zinc-200">Useful</span>, a wrong
            explanation is <span className="text-zinc-200">Wrong cause</span>. A correct dismissal needs nothing, though{' '}
            <span className="text-zinc-200">Noise</span> on a recurring one adds weight.
          </p>
          <p>
            The next triage of the same problem sees the labels of up to five earlier findings, so labelling recurring
            ones teaches Detective your environment. The note is for people; the LLM doesn’t see it.
          </p>
        </div>
      )}
      <div className="mt-3 grid grid-cols-3 gap-2">
        {choices.map((c) => (
          <button
            key={c.feedback}
            onClick={() => send(c.feedback)}
            disabled={give.isPending}
            title={meanings[c.feedback]}
            className={`flex flex-col items-center gap-1 rounded-md px-2 py-2 text-xs font-medium ring-1 transition-colors ring-inset disabled:opacity-60 ${
              f.feedback === c.feedback ? c.active : `text-zinc-300 ring-zinc-700 ${c.style}`
            }`}
          >
            {feedbackLabels[c.feedback]}
            <Kbd>{c.key}</Kbd>
          </button>
        ))}
      </div>
      <textarea
        value={note}
        onChange={(e) => setNote(e.target.value)}
        rows={2}
        placeholder="Note (optional): why, or what it missed"
        className="mt-3 w-full resize-y rounded-md bg-zinc-950/60 px-2.5 py-1.5 text-xs text-zinc-200 ring-1 ring-zinc-800 placeholder:text-zinc-600 focus:ring-violet-500/60 focus:outline-none"
      />
      <div className="mt-2 flex min-h-6 items-center justify-between gap-2 text-xs">
        <span className={give.isError ? 'text-red-300' : 'text-zinc-500'}>
          {give.isPending
            ? 'Saving…'
            : give.isError
              ? `Not saved: ${give.error.message}`
              : f.feedback && f.feedback_at
                ? `${feedbackLabels[f.feedback]}, ${formatAgo(f.feedback_at)}`
                : 'Not reviewed yet'}
        </span>
        {noteChanged && f.feedback ? (
          <button
            onClick={() => send(f.feedback!)}
            className="rounded px-2 py-0.5 text-violet-200 ring-1 ring-violet-500/40 hover:bg-violet-500/15"
          >
            Save note
          </button>
        ) : (
          f.feedback && (
            <button onClick={onNext} className="text-indigo-300 hover:text-indigo-200">
              {hasNext ? 'Next unreviewed →' : 'Back to the list'}
            </button>
          )
        )}
      </div>
      {f.feedback_at && <p className="mt-1 text-[11px] text-zinc-600">{formatFull(f.feedback_at, tz)}</p>}
    </section>
  )
}

const linkLabels: Record<GrafanaLinkData['name'], string> = { query: 'Query in Grafana', logs: 'Logs in Grafana' }

function Signals({
  candidate: c,
  links,
  where,
  tz,
}: {
  candidate: Candidate
  /** Each signal's links into Grafana, in order. */
  links?: GrafanaLinkData[][]
  where?: string
  tz: string
}) {
  return (
    <Panel title={`Signals (${c.signals.length})`}>
      <ul className="divide-y divide-zinc-800">
        {c.signals.map((s, i) => (
          <li key={`${s.id}@${s.start}`} className="py-2 first:pt-0 last:pb-0">
            <div className="flex flex-wrap items-center gap-2 text-xs">
              <span className="rounded bg-indigo-500/10 px-1.5 py-px font-medium text-indigo-300 ring-1 ring-indigo-500/25 ring-inset">
                {s.detector}
              </span>
              <span className="font-mono text-zinc-400">{s.name}</span>
              {s.critical && <SeverityBadge severity="critical" />}
              <span className="ml-auto text-zinc-500">{formatRange(s.start, s.end, tz)}</span>
            </div>
            <p className="mt-1 text-zinc-200">{s.summary}</p>
            <p className="mt-0.5 text-xs text-zinc-500">
              value <span className="font-mono text-zinc-300">{formatNumber(s.value)}</span>, usually{' '}
              <span className="font-mono text-zinc-300">{formatNumber(s.baseline)}</span>
              {s.source && <> · from {s.source}</>}
              {links?.[i]?.map((l) => (
                <span key={l.name}>
                  {' · '}
                  <GrafanaLink href={l.url} title={where}>
                    {linkLabels[l.name] ?? l.name}
                  </GrafanaLink>
                </span>
              ))}
            </p>
            {s.query && (
              <pre className="mt-1 overflow-x-auto rounded bg-zinc-950/70 px-2 py-1 font-mono text-[11px] text-zinc-400">
                {s.query}
              </pre>
            )}
            {s.examples?.map((ex) => (
              <pre
                key={ex}
                className="mt-1 overflow-x-auto rounded bg-zinc-950/70 px-2 py-1 font-mono text-[11px] text-zinc-400"
              >
                {ex}
              </pre>
            ))}
          </li>
        ))}
      </ul>
      {c.changes && c.changes.length > 0 && (
        <div className="mt-3 border-t border-zinc-800 pt-3">
          <h3 className="text-xs font-medium text-zinc-500">Changes before it</h3>
          <ul className="mt-1 space-y-0.5 text-zinc-300">
            {c.changes.map((ch) => (
              <li key={`${ch.at}${ch.detail}`}>
                <span className="mr-2 font-mono text-xs text-zinc-500">{formatShort(ch.at, tz)}</span>
                {ch.detail}
              </li>
            ))}
          </ul>
        </div>
      )}
    </Panel>
  )
}

function EvidenceItem({ item: e, open, toggle }: { item: Evidence; open: boolean; toggle: () => void }) {
  return (
    <div id={`evidence-${e.id}`} className={`rounded-md ring-1 ${open ? 'ring-indigo-500/40' : 'ring-zinc-800'}`}>
      <button onClick={toggle} className="flex w-full items-center gap-2 px-3 py-1.5 text-left hover:bg-zinc-800/50">
        <span className="font-mono text-xs font-semibold text-indigo-300">{e.id}</span>
        <span className="rounded bg-zinc-800 px-1.5 text-[11px] text-zinc-400">{e.kind}</span>
        {e.untrusted && (
          <span
            className="rounded px-1.5 text-[11px] text-amber-300 ring-1 ring-amber-500/30 ring-inset"
            title="Outsiders may control this text, such as request lines in an access log"
          >
            untrusted
          </span>
        )}
        <span className="truncate text-zinc-300">{e.title}</span>
        <span className="ml-auto text-xs text-zinc-600">{open ? '−' : '+'}</span>
      </button>
      {open && (
        <pre className="max-h-96 overflow-auto border-t border-zinc-800 px-3 py-2 font-mono text-xs whitespace-pre-wrap text-zinc-300">
          {e.text}
        </pre>
      )}
    </div>
  )
}

/** The model's tool calls and what they returned, in order. The prompts are left out: the evidence above is them. */
function Investigation({ cs }: { cs: Case }) {
  const steps = useMemo(() => toolSteps(cs.transcript ?? []), [cs.transcript])
  return (
    <Panel
      title="Investigation"
      aside={
        <span className="text-xs text-zinc-500">
          {formatCount(cs.usage.PromptTokens)} prompt and {formatCount(cs.usage.CompletionTokens)} completion tokens
          {cs.usage.Retries > 0 && `, ${cs.usage.Retries} retries`}
        </span>
      }
    >
      {cs.error && <p className="mb-2 text-red-300">{cs.error}</p>}
      {steps.length === 0 ? (
        <p className="text-xs text-zinc-500">The model answered from the evidence without calling a tool.</p>
      ) : (
        <ol className="space-y-2">
          {steps.map((s, i) => (
            <li key={s.id || i}>
              <details className="group rounded-md ring-1 ring-zinc-800">
                <summary className="flex cursor-pointer items-center gap-2 px-3 py-1.5 hover:bg-zinc-800/50">
                  <span className="text-xs text-zinc-600">{i + 1}</span>
                  <span className="font-mono text-xs font-semibold text-violet-300">{s.name}</span>
                  <span className="truncate font-mono text-xs text-zinc-500">{s.args}</span>
                </summary>
                <pre className="max-h-96 overflow-auto border-t border-zinc-800 px-3 py-2 font-mono text-xs whitespace-pre-wrap text-zinc-300">
                  {s.result ?? 'no result recorded'}
                </pre>
              </details>
            </li>
          ))}
        </ol>
      )}
    </Panel>
  )
}

function toolSteps(transcript: Message[]) {
  const results = new Map(transcript.filter((m) => m.role === 'tool').map((m) => [m.tool_call_id ?? '', m.content]))
  return transcript.flatMap((m) =>
    (m.tool_calls ?? []).map((t) => ({
      id: t.id,
      name: t.function.name,
      args: t.function.arguments,
      result: results.get(t.id),
    })),
  )
}

/** The finding and its case as the API returned them, rendered only when opened: a case can be large. */
function RawJSON({ detail }: { detail: Detail }) {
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
