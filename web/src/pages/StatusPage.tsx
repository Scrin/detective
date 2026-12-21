import { useState, type ReactNode } from 'react'
import { Link } from 'react-router'
import { useFindings, useSettings, useStatus, useStore } from '../api/queries'
import type { FiringAlert, MetricMLStats, NoiseSource, Problem, RunnerStats, Status, StoreInfo } from '../api/types'
import { SeverityBadge } from '../components/badges'
import { LoggingPanel } from '../components/LoggingPanel'
import { ErrorBox, GrafanaLink, grafanaTitle, Loading, Panel } from '../components/ui'
import { formatAgo, formatBytes, formatCost, formatCount, formatDuration, formatFull } from '../lib/format'
import { useNow, useTimezone, useTitle } from '../lib/hooks'

function Stat({ label, children, sub }: { label: string; children: ReactNode; sub?: ReactNode }) {
  return (
    <div className="rounded-lg border border-zinc-800 bg-zinc-900/60 px-4 py-3">
      <p className="text-xs text-zinc-500">{label}</p>
      <p className="mt-1 text-lg font-semibold text-zinc-100">{children}</p>
      {sub && <p className="mt-0.5 truncate text-xs text-zinc-500">{sub}</p>}
    </div>
  )
}

/** What's wrong now, from the status; empty, it says so. Problem text can quote a backend's error: text only. */
function Problems({ problems, running, now, tz }: { problems: Problem[]; running: boolean; now: number; tz: string }) {
  if (problems.length === 0) {
    // Before the first evaluation, or in detective serve, nothing is known either way: the phase says why.
    if (!running) return null
    return (
      <section aria-label="Problems now" className="rounded-lg border border-zinc-800 bg-zinc-900/60 px-4 py-3">
        <p className="flex items-center gap-2 text-zinc-300">
          <span className="size-2 shrink-0 rounded-full bg-emerald-400" />
          Nothing is wrong now.
        </p>
      </section>
    )
  }
  return (
    <section aria-label="Problems now" className="rounded-lg border border-amber-500/30 bg-amber-500/10 px-4 py-3">
      <h2 className="text-xs font-semibold tracking-wide text-amber-300 uppercase">
        Problems now <span className="font-normal text-amber-300/70">· {problems.length}</span>
      </h2>
      <ul className="mt-2 space-y-2.5">
        {problems.map((p, i) => (
          <li key={`${p.kind}-${i}`} className="text-sm">
            <p className="break-words text-amber-50">{p.text}</p>
            {(p.since || p.metric) && (
              <p className="mt-0.5 text-xs text-amber-200/60">
                {p.since && <span title={formatFull(p.since, tz)}>since {formatAgo(p.since, now)}</span>}
                {p.since && p.metric && ' · '}
                {p.metric && (
                  <>
                    graph <span className="font-mono text-amber-200/80">{p.metric}</span>
                  </>
                )}
              </p>
            )}
          </li>
        ))}
      </ul>
    </section>
  )
}

export default function StatusPage() {
  const status = useStatus()
  const store = useStore()
  const settings = useSettings()
  const tz = useTimezone()
  const now = useNow(10_000)
  useTitle('Status')
  if (status.isPending) return <Loading what="the status" />
  if (status.isError) return <ErrorBox error={status.error} what="the status" />
  const s = status.data
  const running = s.phase === 'running'
  const errors = s.last_errors ?? []
  const st = s.stats
  const dashboard = settings.data?.dashboard_url

  return (
    <div className="space-y-5">
      <div className="flex flex-wrap items-baseline gap-x-4 gap-y-1">
        <h1 className="text-lg font-semibold text-zinc-50">Status</h1>
        <p className="text-zinc-400">
          Started {formatAgo(s.started, now)} · <span className="font-mono">{s.version}</span>
        </p>
      </div>

      <Problems problems={s.problems ?? []} running={running && !!s.last_evaluation} now={now} tz={tz} />

      <div className="grid grid-cols-2 gap-3 md:grid-cols-4">
        <Stat label="Phase" sub={s.interval && `evaluates every ${s.interval}`}>
          <span className={`inline-flex items-center gap-2 ${running ? '' : 'text-base'}`}>
            <span className={`size-2 shrink-0 rounded-full ${running ? 'bg-emerald-400' : 'bg-amber-400'}`} />
            {s.phase}
          </span>
        </Stat>
        <Stat label="Last evaluation" sub={s.last_evaluation && formatFull(s.last_evaluation, tz)}>
          {s.last_evaluation ? formatAgo(s.last_evaluation, now) : 'not yet'}
        </Stat>
        <Stat label="Evaluated up to" sub={s.evaluated_up_to && formatFull(s.evaluated_up_to, tz)}>
          {s.evaluated_up_to ? formatAgo(s.evaluated_up_to, now) : '—'}
        </Stat>
        <Stat label="Annotations">
          <span className={s.annotations === 'on' ? 'text-zinc-100' : 'text-base text-zinc-400'}>{s.annotations}</span>
        </Stat>
        <Stat label="Open candidates">{s.open_candidates}</Stat>
        <Stat label="Active signals">{s.active_signals}</Stat>
        <Stat label="Log templates" sub={`${formatCount(s.unclassified_templates)} waiting for a class`}>
          {formatCount(s.templates)}
        </Stat>
        <Stat label="Signals watched" sub={`${s.skipped?.length ?? 0} skipped`}>
          {s.signals?.length ?? 0}
        </Stat>
      </div>

      {errors.length > 0 && (
        <section className="rounded-lg border border-red-500/30 bg-red-500/10 px-4 py-3">
          <h2 className="text-xs font-semibold tracking-wide text-red-300 uppercase">Last evaluation’s errors</h2>
          <ul className="mt-1.5 space-y-1 font-mono text-xs break-all text-red-200/90">
            {errors.map((e) => (
              <li key={e}>{e}</li>
            ))}
          </ul>
        </section>
      )}

      <p className="text-xs text-zinc-500">
        {st
          ? `The counts below are since Detective started, ${formatAgo(s.started, now)}, as of the last evaluation.`
          : running
            ? 'The counts below appear after the first evaluation.'
            : 'detective serve shows a store, not a running Detective: only what the store holds is below.'}{' '}
        {dashboard && (
          <GrafanaLink href={dashboard} title={grafanaTitle(settings.data?.grafana)}>
            Their history is on the Detective dashboard in Grafana
          </GrafanaLink>
        )}
      </p>

      {st && (
        <div className="grid grid-cols-1 gap-5 lg:grid-cols-2">
          <Panel title="This Detective">
            <Setup s={s} st={st} tz={tz} />
          </Panel>
          <Panel title="Evaluation">
            <Evaluation st={st} />
          </Panel>
          <Panel title="Triage and the LLM">
            <Triage st={st} now={now} tz={tz} />
          </Panel>
          <Panel title="Logs">
            <Logs st={st} />
          </Panel>
          <Panel title="Delivery">
            <Delivery st={st} now={now} tz={tz} />
          </Panel>
          <Panel title="The store and Detective's own log">
            <StoreAndLog store={store.data} st={st} />
          </Panel>
          {st.metricml && (
            <Panel
              title="Metric ML"
              aside={
                <Link to="/metricml" className="text-xs text-violet-300 hover:text-violet-200">
                  The learned models
                </Link>
              }
            >
              <MetricML ml={st.metricml} now={now} tz={tz} />
            </Panel>
          )}
          {st.alerts && (
            <Panel title="Alerts">
              <dl>
                <Row label="Firing">{st.alerts.firing.toLocaleString('en')}</Row>
                <Row label="Enrichments, last 24 hours">
                  {st.alerts.enrichments.toLocaleString('en')}
                  {st.alerts.enrichments_max > 0 && (
                    <span className="text-zinc-400"> of {st.alerts.enrichments_max.toLocaleString('en')} a day</span>
                  )}
                </Row>
              </dl>
            </Panel>
          )}
        </div>
      )}

      <Panel title="Signals">
        <Signals s={s} st={st} store={store.data} />
      </Panel>

      {!st && store.data && (
        <Panel title="The store">
          <StoreAndLog store={store.data} />
        </Panel>
      )}

      <LoggingPanel />
    </div>
  )
}

/** A label and its value, one row of a panel. */
function Row({ label, children }: { label: ReactNode; children: ReactNode }) {
  return (
    <div className="flex items-baseline justify-between gap-4 border-t border-zinc-800/70 py-1.5 first:border-t-0">
      <dt className="text-zinc-400">{label}</dt>
      <dd className="min-w-0 text-right break-words text-zinc-100 tabular-nums">{children}</dd>
    </div>
  )
}

/** A small table of counts: a header row, then one row each. */
function Counts({ head, rows }: { head: string[]; rows: ReactNode[][] }) {
  return (
    <div className="overflow-x-auto">
      <table className="w-full text-left text-sm tabular-nums">
        <thead className="text-xs text-zinc-500">
          <tr>
            {head.map((h, i) => (
              <th key={h} className={`py-1 pr-4 font-medium last:pr-0 ${i > 0 ? 'text-right' : ''}`}>
                {h}
              </th>
            ))}
          </tr>
        </thead>
        <tbody>
          {rows.map((r, i) => (
            <tr key={i} className="border-t border-zinc-800/70 text-zinc-100">
              {r.map((c, j) => (
                <td key={j} className={`py-1.5 pr-4 last:pr-0 ${j > 0 ? 'text-right whitespace-nowrap' : ''}`}>
                  {c}
                </td>
              ))}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  )
}

/** "anomaly 3, expected 12": a breakdown in words, largest first, or a dash when empty. */
function breakdown(counts: Record<string, number> | null | undefined): string {
  const entries = Object.entries(counts ?? {})
    .filter(([, v]) => v > 0)
    .sort((a, b) => b[1] - a[1] || a[0].localeCompare(b[0]))
  return entries.length ? entries.map(([k, v]) => `${k} ${formatCount(v)}`).join(', ') : '—'
}

const seconds = (s: number) =>
  s < 1 ? `${Math.round(s * 1000)} ms` : s < 60 ? `${s.toFixed(1)} s` : formatDuration(s * 1000)

function Setup({ s, st, tz }: { s: Status; st: RunnerStats; tz: string }) {
  const u = st.setup
  return (
    <div className="space-y-4">
      <dl className="text-sm">
        <Row label="Started">{formatFull(s.started, tz)}</Row>
        <Row label="The start took">
          {seconds(st.start.seconds)}
          <span className="text-zinc-400">
            ; history restored for {st.start.restored}
            {st.start.read_whole > 0 && `, read whole for ${st.start.read_whole}`}
          </span>
        </Row>
        <Row label="Evaluates">
          every {s.interval}, {u.lag} behind now
        </Row>
        <Row label="Triage">
          {u.model ? (
            <>
              <span className="font-mono">{u.model}</span>
              {u.prompt && <span className="text-zinc-400"> with {u.prompt}</span>}
            </>
          ) : (
            <span className="text-zinc-400">off: no llm section</span>
          )}
        </Row>
        {u.classify_model && (
          <Row label="Template classes">
            <span className="font-mono">{u.classify_model}</span>
          </Row>
        )}
        <Row label="Notifies">
          {u.min_severity} and above, at most {u.max_per_day ? `${u.max_per_day} a day` : 'any number a day'}
        </Row>
        {(s.scopes?.length ?? 0) > 0 && <Row label="Log scopes">{s.scopes!.join(', ')}</Row>}
      </dl>
      <Counts
        head={['Source', 'Host', 'Through']}
        rows={u.sources.map((x) => [
          <span className="font-mono text-zinc-300">{x.name}</span>,
          <span className="font-mono text-xs break-all">{x.host}</span>,
          <span className="text-zinc-400">{x.via || '—'}</span>,
        ])}
      />
    </div>
  )
}

function Evaluation({ st }: { st: RunnerStats }) {
  const e = st.evaluation
  const slowest = [...st.signals].sort((a, b) => b.seconds - a.seconds).slice(0, 5)
  return (
    <div className="space-y-4">
      <dl className="text-sm">
        <Row label="The last one took">{seconds(e.seconds)}</Row>
        <Row label="Evaluations">
          {formatCount(e.ok + e.failed)}
          {e.failed > 0 && <span className="text-amber-300"> ({formatCount(e.failed)} with failed reads)</span>}
        </Row>
        <Row label="Reads that failed">{formatCount(e.read_errors)}</Row>
      </dl>
      <Counts
        head={['Backend', 'Requests', 'Failed']}
        rows={e.queries.map((q) => [
          <span className="font-mono text-zinc-300">{q.backend}</span>,
          formatCount(q.ok + q.errors),
          q.errors ? <span className="text-amber-300">{formatCount(q.errors)}</span> : '0',
        ])}
      />
      <div>
        <h3 className="mb-1 text-xs text-zinc-500">The slowest signals at the last evaluation</h3>
        <Counts
          head={['Signal', 'Time', 'Series']}
          rows={slowest.map((x) => [
            <span className="font-mono text-xs text-zinc-300">{x.name}</span>,
            seconds(x.seconds),
            formatCount(x.series),
          ])}
        />
      </div>
    </div>
  )
}

function Triage({ st, now, tz }: { st: RunnerStats; now: number; tz: string }) {
  const t = st.triage
  const l = st.llm
  const cost = l.purposes.reduce((sum, p) => sum + p.cost, 0)
  // Counted when models have prices, or when a provider reported a cost without them.
  const costed = l.priced || cost > 0
  return (
    <div className="space-y-4">
      <dl className="text-sm">
        <Row label="Waiting for triage">
          {t.waiting}
          {t.judging > 0 && <span className="text-zinc-400">, {t.judging} being judged</span>}
          {t.oldest && <span className="text-zinc-400">; the oldest since {formatAgo(t.oldest, now)}</span>}
        </Row>
        <Row label="The last triage">
          {t.last ? (
            <>
              <span title={formatFull(t.last.at, tz)}>{formatAgo(t.last.at, now)}</span>
              <span className="text-zinc-400">, took {seconds(t.last.seconds)}; </span>
              {t.last.error ? (
                <span className="text-amber-300">failed: {t.last.error}</span>
              ) : (
                <Link to={`/findings/${t.last.short_id}`} className="text-indigo-300 hover:text-indigo-200">
                  {t.last.verdict}, {t.last.severity}
                </Link>
              )}
            </>
          ) : (
            <span className="text-zinc-400">none since the start</span>
          )}
        </Row>
        <Row label="Verdicts">{breakdown(t.judgements)}</Row>
        <Row label="LLM failures">{breakdown(l.errors)}</Row>
        <Row label="Waiting for requests_per_minute">
          {l.paced ? `${seconds(l.pacing_wait)} on average, over ${formatCount(l.paced)} requests` : '—'}
        </Row>
        <Row label="Cost since the start">
          {costed ? (
            <>
              {formatCost(cost, l.currency)}
              {l.unpriced.length > 0 && (
                <span className="text-amber-300">
                  ; none for {l.unpriced.join(', ')}: give {l.unpriced.length > 1 ? 'them prices' : 'it a price'} in
                  llm.prices
                </span>
              )}
            </>
          ) : (
            <span className="text-zinc-400">
              not counted: give the models prices in llm.prices, or use a provider that reports what requests cost
            </span>
          )}
        </Row>
      </dl>
      <Counts
        head={['LLM requests', 'Answered', 'Failed', 'Retried', 'Tokens', 'Cached', ...(costed ? ['Cost'] : [])]}
        rows={l.purposes.map((p) => [
          <span className="text-zinc-300">{p.purpose}</span>,
          formatCount(p.ok),
          p.errors ? <span className="text-amber-300">{formatCount(p.errors)}</span> : '0',
          formatCount(p.retries),
          formatCount(p.tokens),
          p.prompt_tokens ? `${Math.round((100 * p.cached_tokens) / p.prompt_tokens)}%` : '—',
          ...(costed ? [formatCost(p.cost, l.currency)] : []),
        ])}
      />
    </div>
  )
}

function Logs({ st }: { st: RunnerStats }) {
  const t = st.templates
  if (st.scopes.length === 0) return <p className="text-xs text-zinc-500">No log scopes: Detective reads no logs.</p>
  return (
    <div className="space-y-4">
      <Counts
        head={['Scope', 'Lines', 'Reads', 'Failed', 'Cut', 'New templates', 'Behind']}
        rows={st.scopes.map((x) => [
          <span className="font-mono text-zinc-300">{x.name}</span>,
          formatCount(x.lines),
          formatCount(x.reads),
          x.reads_failed ? <span className="text-amber-300">{formatCount(x.reads_failed)}</span> : '0',
          formatCount(x.truncated),
          formatCount(x.templates_created),
          x.last_read ? seconds(x.lag) : '—',
        ])}
      />
      <dl className="text-sm">
        <Row label="Templates">
          {formatCount(t.known)}
          <span className="text-zinc-400">
            ; {formatCount(t.waiting)} waiting for a class
            {t.waiting > 0 && `, the oldest for ${seconds(t.oldest_wait)}`}
          </span>
        </Row>
        <Row label="Classes the LLM gave">{breakdown(t.classified)}</Row>
        <Row label="Decided by keywords instead">{formatCount(t.fell_back)}</Row>
      </dl>
    </div>
  )
}

function Delivery({ st, now, tz }: { st: RunnerStats; now: number; tz: string }) {
  const d = st.delivery
  return (
    <div className="space-y-4">
      <dl className="text-sm">
        <Row label="Notifications sent">
          {formatCount(d.sent)}
          {d.failed > 0 && <span className="text-amber-300"> ({formatCount(d.failed)} failed)</span>}
        </Row>
        <Row label="Waiting to be sent again">{d.unsent}</Row>
        <Row label="In the last 24 hours">
          {d.last_day}
          <span className="text-zinc-400">{st.setup.max_per_day ? ` of at most ${st.setup.max_per_day}` : ''}</span>
        </Row>
        <Row label="What the gate decided">{breakdown(d.decisions)}</Row>
        <Row label="Annotations">
          <span className={d.annotations === 'on' ? '' : 'text-zinc-400'}>{d.annotations}</span>
          <span className="text-zinc-400">
            ; {breakdown(d.annotations_written)}
            {d.annotation_errors > 0 && `; ${formatCount(d.annotation_errors)} failed`}
          </span>
        </Row>
      </dl>
      {d.firing.length > 0 && <FiringAlerts firing={d.firing} now={now} tz={tz} />}
      {d.alertmanagers.length > 0 && (
        <Counts
          head={['Alertmanager', 'Posts', 'Failed', 'Last']}
          rows={d.alertmanagers.map((a) => [
            <span className="font-mono text-zinc-300">{a.name}</span>,
            formatCount(a.posts),
            a.errors ? <span className="text-amber-300">{formatCount(a.errors)}</span> : '0',
            a.last ? (
              <span title={a.last_error ?? formatFull(a.last, tz)} className={a.last_error ? 'text-amber-300' : ''}>
                {formatAgo(a.last, now)}
                {a.last_error ? ', failed' : ''}
              </span>
            ) : (
              '—'
            ),
          ])}
        />
      )}
    </div>
  )
}

/**
 * The alerts firing, the longest first, so one firing long is seen; each with its finding's title when the last week's
 * findings have it, as the status has none.
 */
function FiringAlerts({ firing, now, tz }: { firing: FiringAlert[]; now: number; tz: string }) {
  const findings = useFindings('7d')
  const titles = new Map((findings.data ?? []).map((f) => [f.short_id, f.verdict.title]))
  return (
    <Counts
      head={['Alerts firing', 'Severity', 'Since']}
      rows={firing.map((a) => [
        <Link to={`/findings/${a.finding}`} className="text-zinc-200 hover:text-white">
          {titles.get(a.finding) ?? a.finding}
        </Link>,
        <SeverityBadge severity={a.severity} />,
        <span title={formatFull(a.since, tz)}>
          {formatAgo(a.since, now)}
          {a.shadow && <span className="text-zinc-400">, would be in shadow mode</span>}
        </span>,
      ])}
    />
  )
}

function MetricML({ ml, now, tz }: { ml: MetricMLStats; now: number; tz: string }) {
  return (
    <dl className="text-sm">
      <Row label="Started">
        {formatAgo(ml.started, now)}
        <span className="text-zinc-400">
          ; {formatCount(ml.restored)} series' models restored from the store, {formatCount(ml.resumed)} of them where
          they stood at the last stop
        </span>
      </Row>
      <Row label="Series modelled">
        {formatCount(ml.series)}
        <span className="text-zinc-400">
          {' '}
          with {formatCount(ml.models)} models
          {ml.series > 0 && `, ${(ml.models / ml.series).toFixed(1)} a series`}
        </span>
      </Row>
      <Row label="Anomalous now">
        <span className={ml.anomalous > 0 ? 'text-rose-300' : ''}>{formatCount(ml.anomalous)}</span>
      </Row>
      <Row label="Signals open now">
        {ml.open.join + ml.open.open}
        <span className="text-zinc-400">
          : {ml.open.join} joining only, {ml.open.open} opening candidates
        </span>
      </Row>
      <Row label="Signals since the start">
        {formatCount(ml.raised.join)}
        <span className="text-zinc-400">
          ; {formatCount(ml.raised.open)} promoted
          {ml.cap_per_day > 0 && `, ${formatCount(ml.raised.capped)} held back by the cap of ${ml.cap_per_day} a day`}
          {ml.habitual_days > 0 && `, ${formatCount(ml.raised.habitual)} joining only as their family is habitual`}
          {`, ${formatCount(ml.raised.join_only)} as their family only joins, ${formatCount(ml.raised.change)} as they began just after a change`}
        </span>
      </Row>
      {ml.habitual_days > 0 && (
        <Row label="Habitual families">
          {formatCount(ml.habitual_families)}
          <span className="text-zinc-400">
            : their signals came on {ml.habitual_days} or more of the 7 days before on their entity, so they only join
          </span>
        </Row>
      )}
      <Row label="Candidates they took part in">
        {formatCount(ml.candidates.alone + ml.candidates.led + ml.candidates.joined)}
        <span className="text-zinc-400">
          : {formatCount(ml.candidates.alone)} alone, {formatCount(ml.candidates.led)} led,{' '}
          {formatCount(ml.candidates.joined)} joined
        </span>
      </Row>
      <Row label="The last evaluation took">{seconds(ml.seconds)}</Row>
      <Row label="Last checkpoint">
        {ml.saved_at ? <span title={formatFull(ml.saved_at, tz)}>{formatAgo(ml.saved_at, now)}</span> : 'not yet'}
        <span className="text-zinc-400">; {formatCount(ml.saved)} states saved</span>
      </Row>
      {ml.backfill && (
        <Row label="New series' history">
          {ml.backfill.waiting > 0 ? `${formatCount(ml.backfill.waiting)} waiting` : 'none waiting'}
          {ml.backfill.waiting > 0 && (
            <span title="At metricml.backfill_rate and backfill_query_rate; slower when the metrics store answers slowly">
              , about {formatDuration(ml.backfill.remaining_seconds * 1000)} left
            </span>
          )}
          {ml.backfill.oldest && (
            <span className="text-zinc-400" title={formatFull(ml.backfill.oldest, tz)}>
              , the oldest waiting for {formatDuration(now - new Date(ml.backfill.oldest).getTime())}
            </span>
          )}
          <span className="text-zinc-400">
            ; since the start {formatCount(ml.backfill.found)} read, {formatCount(ml.backfill.empty)} with nothing to
            learn from, {formatCount(ml.backfill.not_found)} not in the metrics store
          </span>
          {ml.backfill.failed > 0 && (
            <span className="text-amber-300" title={ml.backfill.error}>
              , {formatCount(ml.backfill.failed)} failed
            </span>
          )}
        </Row>
      )}
    </dl>
  )
}

function StoreAndLog({ store, st }: { store?: StoreInfo; st?: RunnerStats }) {
  return (
    <div className="space-y-4">
      {store ? (
        <>
          <dl className="text-sm">
            <Row label="Database">
              <span className="text-zinc-400">PostgreSQL {store.server}, </span>
              {formatBytes(store.database_bytes)}
            </Row>
            <Row label="What a restart starts from">
              <span className="text-zinc-400">baselines </span>
              {formatBytes(store.snapshots.baselines ?? 0)}
              <span className="text-zinc-400">, log rates </span>
              {formatBytes(store.snapshots.log_rates ?? 0)}
            </Row>
          </dl>
          <Counts
            head={['Table', 'Rows', 'Size']}
            rows={Object.entries(store.rows)
              .sort((a, b) => (store.bytes[b[0]] ?? 0) - (store.bytes[a[0]] ?? 0) || b[1] - a[1])
              .map(([k, v]) => [
                <span className="font-mono text-zinc-300">{k}</span>,
                formatCount(v),
                formatBytes(store.bytes[k] ?? 0),
              ])}
          />
        </>
      ) : (
        <p className="text-xs text-zinc-500">Reading the store…</p>
      )}
      {st && (
        <dl className="text-sm">
          <Row label="Lines Detective logged">{breakdown(st.logged)}</Row>
        </dl>
      )}
    </div>
  )
}

type SortKey = 'name' | 'series' | 'seconds' | 'active' | 'candidates' | 'noise'

/**
 * Every signal: the runner's numbers at the last evaluation, joined by name with the candidates it took part in
 * lately and their feedback, from the store. Under detective serve only the store's half.
 */
function Signals({ s, st, store }: { s: Status; st?: RunnerStats; store?: StoreInfo }) {
  const [sort, setSort] = useState<SortKey>('candidates')
  const counts = new Map((store?.signals ?? []).map((x) => [x.name, x]))
  const names = st ? st.signals.map((x) => x.name) : [...counts.keys()]
  const live = new Map((st?.signals ?? []).map((x) => [x.name, x]))
  const empty: NoiseSource = {
    name: '',
    candidates: 0,
    findings: 0,
    would_notify: 0,
    feedback: { useful: 0, noise: 0, 'wrong-cause': 0, none: 0 },
  }
  const rows = names.map((name) => ({ name, live: live.get(name), store: counts.get(name) ?? empty }))
  const key = (r: (typeof rows)[number]): number | string => {
    switch (sort) {
      case 'name':
        return r.name
      case 'series':
        return -(r.live?.series ?? 0)
      case 'seconds':
        return -(r.live?.seconds ?? 0)
      case 'active':
        return -(r.live?.active ?? 0)
      case 'candidates':
        return -r.store.candidates
      case 'noise':
        return -(r.store.feedback.noise + r.store.feedback['wrong-cause'])
    }
  }
  rows.sort((a, b) => {
    const x = key(a)
    const y = key(b)
    return (
      (typeof x === 'number' && typeof y === 'number' ? x - y : String(x).localeCompare(String(y))) ||
      a.name.localeCompare(b.name)
    )
  })
  const head = (k: SortKey | undefined, label: string, right = true) => (
    <th className={`py-1 pr-4 font-medium whitespace-nowrap last:pr-0 ${right ? 'w-px text-right' : ''}`}>
      {k ? (
        <button
          onClick={() => setSort(k)}
          aria-pressed={sort === k}
          className={`hover:text-zinc-300 ${sort === k ? 'text-zinc-200' : ''}`}
        >
          {label}
          {sort === k ? ' ↓' : ''}
        </button>
      ) : (
        label
      )}
    </th>
  )
  const days = store?.days ?? 7
  return (
    <div className="space-y-3">
      <div className="overflow-x-auto">
        <table className="w-full text-left text-sm tabular-nums">
          <thead className="text-xs text-zinc-500">
            <tr>
              {head('name', 'Signal', false)}
              {st && head(undefined, 'Detectors', false)}
              {st && head('series', 'Series')}
              {st && head('seconds', 'Time')}
              {st && head('active', 'Active')}
              {head('candidates', `Candidates, ${days} d`)}
              {head(undefined, 'Would notify')}
              {head(undefined, 'Useful')}
              {head('noise', 'Noise')}
              {head(undefined, 'Not reviewed')}
            </tr>
          </thead>
          <tbody>
            {rows.map((r) => (
              <tr key={r.name} className="border-t border-zinc-800/70 text-zinc-100">
                <td className="py-1.5 pr-4 font-mono text-xs whitespace-nowrap text-zinc-300">{r.name}</td>
                {st && (
                  <td className="py-1.5 pr-4 text-xs text-zinc-400">
                    {(r.live?.detectors ?? []).join(', ')}
                    {r.live?.source === 'logs' && <span className="text-zinc-500"> · logs</span>}
                  </td>
                )}
                {st && <td className="py-1.5 pr-4 text-right whitespace-nowrap">{formatCount(r.live?.series ?? 0)}</td>}
                {st && (
                  <td className="py-1.5 pr-4 text-right whitespace-nowrap">{r.live ? seconds(r.live.seconds) : '—'}</td>
                )}
                {st && (
                  <td className="py-1.5 pr-4 text-right whitespace-nowrap">
                    {r.live?.active ? <span className="text-violet-300">{r.live.active}</span> : '0'}
                  </td>
                )}
                <td className="py-1.5 pr-4 text-right whitespace-nowrap">{formatCount(r.store.candidates)}</td>
                <td className="py-1.5 pr-4 text-right whitespace-nowrap">{r.store.would_notify}</td>
                <td className="py-1.5 pr-4 text-right whitespace-nowrap">{r.store.feedback.useful}</td>
                <td className="py-1.5 pr-4 text-right whitespace-nowrap">
                  {r.store.feedback.noise + r.store.feedback['wrong-cause']}
                </td>
                <td className="py-1.5 text-right text-zinc-500">{r.store.feedback.none}</td>
              </tr>
            ))}
            {(s.skipped ?? []).map((k) => (
              <tr key={k.name} className="border-t border-zinc-800/70 text-zinc-500">
                <td className="py-1.5 pr-4 font-mono text-xs whitespace-nowrap">{k.name}</td>
                <td colSpan={st ? 9 : 5} className="py-1.5 text-xs">
                  skipped: {k.reason}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      <p className="text-[11px] text-zinc-500">
        {st ? 'Series, time and active signals are from the last evaluation. ' : ''}Candidates are those the signal took
        part in over the last {days} days, with the feedback their findings got; noise includes wrong cause. A signal
        with many candidates, mostly noise, is the one to tune first.
      </p>
    </div>
  )
}
