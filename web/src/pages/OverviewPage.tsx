import type { ReactNode } from 'react'
import { Link, useSearchParams } from 'react-router'
import { useOverview, useRules, useSettings } from '../api/queries'
import type {
  FeedbackCounts,
  Involvement,
  MetricMLValue,
  NoiseSource,
  Overview,
  OverviewDay,
  RecurringProblem,
  RulesReport,
  Spread,
} from '../api/types'
import { ColumnChart, type Series } from '../components/ColumnChart'
import { ErrorBox, Loading, Panel } from '../components/ui'
import { formatCost, formatCount, formatDay, formatDuration } from '../lib/format'
import { useTimezone, useTitle } from '../lib/hooks'

const verdictSeries: Series[] = [
  { key: 'anomaly', label: 'anomaly', color: 'var(--chart-anomaly)' },
  { key: 'expected', label: 'expected', color: 'var(--chart-expected)' },
  { key: 'inconclusive', label: 'inconclusive or untriaged', color: 'var(--chart-inconclusive)' },
]
const notifySeries: Series[] = [{ key: 'notify', label: 'would notify', color: 'var(--chart-notify)' }]
const candidateSeries: Series[] = [
  { key: 'new', label: 'new', color: 'var(--chart-new)' },
  { key: 'recurring', label: 'seen before at this time of day', color: 'var(--chart-recurring)' },
]
const tokenSeries: Series[] = [{ key: 'tokens', label: 'tokens', color: 'var(--chart-neutral)' }]
const costSeries: Series[] = [{ key: 'cost', label: 'cost', color: 'var(--chart-neutral)' }]

/** The periods the overview offers, and the API's query for each. */
const periods = [
  { value: '24h', label: '24 h', since: '24h' },
  { value: '7d', label: '7 d', since: '168h' },
  { value: '30d', label: '30 d', since: '720h' },
  { value: 'all', label: 'All time', since: '' },
] as const

type PeriodValue = (typeof periods)[number]['value']

/** The period and prompt version, in the URL so they can be bookmarked: 30 days unless it says otherwise. */
function usePeriod() {
  const [params, setParams] = useSearchParams()
  const from = params.get('since') ?? ''
  const period: PeriodValue | 'since' = from
    ? 'since'
    : (periods.find((p) => p.value === params.get('period'))?.value ?? '30d')
  const prompt = params.get('prompt') ?? ''
  const query = new URLSearchParams()
  if (period === 'since') query.set('from', from)
  else {
    const since = periods.find((p) => p.value === period)!.since
    if (since) query.set('since', since)
  }
  if (prompt) query.set('prompt', prompt)
  const set = (changes: Record<string, string>) =>
    setParams(
      (prev) => {
        const next = new URLSearchParams(prev)
        for (const [k, v] of Object.entries(changes)) {
          if (v) next.set(k, v)
          else next.delete(k)
        }
        return next
      },
      { replace: true },
    )
  return { period, from, prompt, query: query.toString(), set }
}

/** A numeric column's class: as narrow as its numbers, so the name column gets the room. */
const num = 'w-px py-1 pr-4 text-right font-medium whitespace-nowrap'

const percent = (v: number) => `${Math.round(v * 100)}%`
const perDay = (v: number) => (v < 10 ? v.toFixed(1) : String(Math.round(v)))
const seconds = (s: number) => formatDuration(s * 1000)
const reviewed = (c: FeedbackCounts) => c.useful + c.noise + c['wrong-cause']
/** The useful share among the reviewed, or a dash before any is. */
const usefulShare = (c: FeedbackCounts) => (reviewed(c) ? percent(c.useful / reviewed(c)) : '—')

export default function OverviewPage() {
  const tz = useTimezone()
  const settings = useSettings()
  const { period, from, prompt, query, set } = usePeriod()
  useTitle('Overview')
  const overview = useOverview(query)

  if (overview.isPending) return <Loading what="the overview" />
  if (overview.isError) return <ErrorBox error={overview.error} what="the overview" />
  const o = overview.data
  const shadow = settings.data?.shadow ?? false

  const periodButton = (p: (typeof periods)[number]) => (
    <button
      key={p.value}
      onClick={() => set({ period: p.value === '30d' ? '' : p.value, since: '' })}
      aria-pressed={period === p.value}
      className={`rounded px-2.5 py-1 text-xs font-medium ${
        period === p.value ? 'bg-zinc-700 text-zinc-50' : 'text-zinc-400 hover:text-zinc-200'
      }`}
    >
      {p.label}
    </button>
  )

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-baseline gap-x-6 gap-y-2">
        <h1 className="text-lg font-semibold text-zinc-50">Overview</h1>
        <p className="text-zinc-400">
          What Detective found from {formatDay(o.from, tz)}, and how well it judged it
          {o.prompt ? `, for the findings ${o.prompt} judged` : ''}
        </p>
      </div>

      <div className="flex flex-wrap items-center gap-2">
        <div className="inline-flex rounded-md bg-zinc-900 p-0.5 ring-1 ring-zinc-800">{periods.map(periodButton)}</div>
        <label className="flex items-center gap-1.5 text-xs text-zinc-400">
          since
          <input
            type="date"
            value={from}
            onChange={(e) => set({ since: e.target.value, period: '' })}
            className={`rounded-md bg-zinc-900 px-2 py-0.5 text-xs [color-scheme:dark] ring-1 ring-zinc-800 focus:outline-none ${
              from ? 'text-zinc-100' : 'text-zinc-500'
            }`}
          />
        </label>
        <select
          value={prompt}
          onChange={(e) => set({ prompt: e.target.value })}
          className={`rounded-md bg-zinc-900 px-2 py-1 text-xs ring-1 ring-zinc-800 focus:outline-none ${
            prompt ? 'text-zinc-100' : 'text-zinc-400'
          }`}
          aria-label="Prompt version"
        >
          <option value="">Every prompt version</option>
          {o.prompts.map((v) => (
            <option key={v.prompt} value={v.prompt}>
              {v.prompt} ({v.findings})
            </option>
          ))}
        </select>
        {o.prompts.length > 1 && !prompt && (
          <span className="text-xs text-zinc-500">
            Triage changed between prompt versions: the table below compares them.
          </span>
        )}
        {overview.isFetching && <span className="text-xs text-zinc-500">Updating…</span>}
      </div>

      {o.totals.candidates === 0 && o.totals.findings === 0 ? (
        <Panel>
          <p className="text-zinc-300">Nothing in this period.</p>
          <p className="mt-1 text-xs text-zinc-500">
            Candidates appear when a signal opens: something changed against its baseline, or a log template is new. Try
            a longer period.
          </p>
        </Panel>
      ) : (
        <Body o={o} shadow={shadow} tz={tz} />
      )}
    </div>
  )
}

function Body({ o, shadow, tz }: { o: Overview; shadow: boolean; tz: string }) {
  const t = o.totals
  return (
    <>
      <div className="grid grid-cols-2 gap-3 md:grid-cols-4 xl:grid-cols-7">
        <Tile label="Candidates" value={formatCount(t.candidates)} detail={`from ${formatCount(t.signals)} signals`} />
        <Tile
          label="Findings"
          value={formatCount(t.findings)}
          detail={t.judged === t.findings ? 'all judged by the LLM' : `${formatCount(t.judged)} judged by the LLM`}
        />
        <Tile
          label="Anomalies"
          value={formatCount(t.anomalies)}
          detail={t.findings ? `${percent(t.anomalies / t.findings)} of findings` : 'no findings'}
        />
        <Tile
          label="Would notify, a day"
          value={perDay(t.would_notify / o.days)}
          detail={`${formatCount(t.would_notify)} in ${o.days < 2 ? '1 day' : `${Math.round(o.days)} days`}${
            shadow ? '; none sent in shadow mode' : `; ${formatCount(t.notified)} sent`
          }`}
        />
        <Tile
          label="Useful, of those that would notify"
          value={t.would_notify_reviewed ? percent(t.would_notify_useful / t.would_notify_reviewed) : '—'}
          detail={`${t.would_notify_useful} of ${t.would_notify_reviewed} reviewed`}
        />
        <Tile
          label="Waiting for review"
          value={formatCount(t.to_review)}
          detail={
            t.to_review ? (
              <Link to="/?notify=1&range=30d" className="text-indigo-300 hover:text-indigo-200">
                Review those that would notify
              </Link>
            ) : (
              'every finding that would notify has feedback'
            )
          }
        />
        <Tile
          label="Time to a verdict"
          value={o.triage.time_to_verdict.count ? seconds(o.triage.time_to_verdict.median) : '—'}
          detail={
            o.triage.time_to_verdict.count
              ? `median; 90th percentile ${seconds(o.triage.time_to_verdict.p90)}`
              : 'no verdicts with a time'
          }
        />
      </div>

      <div className="grid grid-cols-1 gap-4 lg:grid-cols-3">
        <Panel title="From signals to notifications">
          <Funnel o={o} shadow={shadow} />
        </Panel>
        <Panel title="Findings a day, by verdict" className="lg:col-span-2">
          <ColumnChart
            title="Findings a day, by verdict"
            columns={o.daily.map((d) => ({ day: d.day, values: { ...d.verdicts } }))}
            series={verdictSeries}
          />
        </Panel>
      </div>

      <div className="grid grid-cols-1 gap-4 lg:grid-cols-3">
        <Panel title="Would notify, a day">
          <ColumnChart
            title="Findings that would notify, a day"
            columns={o.daily.map((d) => ({ day: d.day, values: { notify: d.would_notify } }))}
            series={notifySeries}
            maxLabels={4}
          />
        </Panel>
        <Panel title="Candidates a day">
          <ColumnChart
            title="Candidates a day, new or seen before"
            columns={o.daily.map((d) => ({
              day: d.day,
              values: { new: d.candidates - d.recurring, recurring: d.recurring },
            }))}
            series={candidateSeries}
            maxLabels={4}
          />
        </Panel>
        <Panel title="Signals a day, by detector">
          <SignalsByDetector daily={o.daily} />
        </Panel>
      </div>

      <div className="grid grid-cols-1 gap-4 lg:grid-cols-2">
        <Panel title="Feedback">
          <FeedbackTables o={o} />
        </Panel>
        <Panel title="Triage">
          <TriagePanel o={o} />
        </Panel>
      </div>

      {o.metricml && (
        <Panel title="What the learned models added">
          <MetricMLValueTable v={o.metricml} />
        </Panel>
      )}

      {o.by_prompt.length > 0 && (
        <Panel title="Prompt versions">
          <PromptTable o={o} />
        </Panel>
      )}

      <div className="grid grid-cols-1 gap-4 lg:grid-cols-2">
        <Panel title="Signals that start the most candidates">
          <NoiseTable sources={o.noise.signals} kind="signal" />
        </Panel>
        <Panel title="Entities with the most candidates">
          <NoiseTable sources={o.noise.entities} kind="entity" />
        </Panel>
      </div>

      <Panel title="Problems found again and again">
        <ProblemsTable o={o} tz={tz} />
      </Panel>
    </>
  )
}

/** A headline number with what it counts. */
function Tile({ label, value, detail }: { label: string; value: string; detail: ReactNode }) {
  return (
    <section aria-label={label} className="rounded-lg border border-zinc-800 bg-zinc-900/60 px-4 py-3">
      <h2 className="text-xs text-zinc-400">{label}</h2>
      <p className="mt-1 text-2xl font-semibold text-zinc-50 tabular-nums">{value}</p>
      <div className="mt-1 text-xs text-zinc-500">{detail}</div>
    </section>
  )
}

/** The period's stages, each a bar as long as its count against the first: one hue, since it's one measure. */
function Funnel({ o, shadow }: { o: Overview; shadow: boolean }) {
  const t = o.totals
  const stages = [
    { label: 'Signals', value: t.signals, note: 'something changed against its baseline' },
    { label: 'Candidates', value: t.candidates, note: 'signals grouped into possible incidents' },
    { label: 'Judged by the LLM', value: t.judged, note: 'triaged, with a verdict' },
    { label: 'Anomalies', value: t.anomalies, note: 'the verdict says something is wrong' },
    { label: 'Would notify', value: t.would_notify, note: 'anomalies sure and severe enough' },
    { label: 'Notified', value: t.notified, note: shadow ? 'none: shadow mode' : 'sent to Alertmanager' },
  ]
  const top = Math.max(1, ...stages.map((s) => s.value))
  return (
    <ol className="space-y-2.5">
      {stages.map((s) => (
        <li key={s.label}>
          <div className="flex items-baseline justify-between gap-3 text-xs">
            <span className="text-zinc-300">{s.label}</span>
            <span className="font-semibold text-zinc-100 tabular-nums">{formatCount(s.value)}</span>
          </div>
          <div className="mt-1 h-2 rounded-sm bg-zinc-800/70" aria-hidden>
            <div
              className="h-full rounded-sm bg-indigo-400/80"
              style={{ width: `${s.value ? Math.max(1, (s.value / top) * 100) : 0}%` }}
            />
          </div>
          <p className="mt-0.5 text-[11px] text-zinc-500">{s.note}</p>
        </li>
      ))}
    </ol>
  )
}

/**
 * Signals a day as small multiples, one row a detector on a shared scale: ten detectors are too many colours for one
 * chart, and a shared scale keeps the rows comparable.
 */
function SignalsByDetector({ daily }: { daily: OverviewDay[] }) {
  const totals = new Map<string, number>()
  for (const d of daily) for (const [k, v] of Object.entries(d.signals)) totals.set(k, (totals.get(k) ?? 0) + v)
  const detectors = [...totals.entries()].sort((a, b) => b[1] - a[1] || a[0].localeCompare(b[0]))
  if (detectors.length === 0) return <p className="text-xs text-zinc-500">No signals in this period.</p>
  const top = Math.max(1, ...daily.flatMap((d) => Object.values(d.signals)))
  const day = (d: string) => formatDay(`${d}T12:00:00Z`, 'UTC')
  return (
    <div>
      <ul className="space-y-2.5">
        {detectors.map(([name, total]) => (
          <li key={name} className="grid grid-cols-[5.5rem_1fr_3rem] items-end gap-2">
            <span className="truncate font-mono text-xs leading-none text-zinc-400">{name}</span>
            <div
              className="flex h-7 items-end gap-px border-b border-zinc-700"
              role="img"
              aria-label={`${name}: ${formatCount(total)} signals`}
            >
              {daily.map((d) => {
                const v = d.signals[name] ?? 0
                return (
                  <div
                    key={d.day}
                    title={`${day(d.day)}: ${v}`}
                    className="min-w-0 flex-1 rounded-t-[1px] bg-[var(--chart-neutral)]"
                    style={{ height: v ? `${Math.max(8, (v / top) * 100)}%` : 0 }}
                  />
                )
              })}
            </div>
            <span className="text-right text-xs leading-none text-zinc-200 tabular-nums">{formatCount(total)}</span>
          </li>
        ))}
      </ul>
      <p className="mt-2 text-[11px] text-zinc-500">Each row on the same scale, the busiest day {formatCount(top)}.</p>
    </div>
  )
}

function FeedbackRow({ label, c }: { label: ReactNode; c: FeedbackCounts }) {
  return (
    <tr className="border-t border-zinc-800/70">
      <td className="py-1.5 pr-4 text-zinc-300">{label}</td>
      <td className="py-1.5 pr-4 text-right text-zinc-100">{c.useful}</td>
      <td className="py-1.5 pr-4 text-right text-zinc-100">{c.noise}</td>
      <td className="py-1.5 pr-4 text-right text-zinc-100">{c['wrong-cause']}</td>
      <td className="py-1.5 pr-4 text-right text-zinc-500">{c.none}</td>
      <td className="py-1.5 text-right text-zinc-300">{usefulShare(c)}</td>
    </tr>
  )
}

function FeedbackHead({ first }: { first: string }) {
  return (
    <thead className="text-xs text-zinc-500">
      <tr>
        <th className="py-1 pr-4 font-medium">{first}</th>
        <th className="py-1 pr-4 text-right font-medium">Useful</th>
        <th className="py-1 pr-4 text-right font-medium">Noise</th>
        <th className="py-1 pr-4 text-right font-medium">Wrong cause</th>
        <th className="py-1 pr-4 text-right font-medium">Not reviewed</th>
        <th className="py-1 text-right font-medium">Useful share</th>
      </tr>
    </thead>
  )
}

/** Feedback by verdict and by severity: an anomaly marked noise, or an expected finding marked useful, is a miss. */
function FeedbackTables({ o }: { o: Overview }) {
  const f = o.feedback
  const empty: FeedbackCounts = { useful: 0, noise: 0, 'wrong-cause': 0, none: 0 }
  return (
    <div className="space-y-4 overflow-x-auto">
      <table className="w-full text-left text-sm tabular-nums">
        <FeedbackHead first="Verdict" />
        <tbody>
          <FeedbackRow label="anomaly" c={f.by_verdict.anomaly ?? empty} />
          <FeedbackRow label="expected" c={f.by_verdict.expected ?? empty} />
          <FeedbackRow label="inconclusive or untriaged" c={f.by_verdict.inconclusive ?? empty} />
          <FeedbackRow label={<span className="text-zinc-100">would notify</span>} c={f.would_notify} />
          <FeedbackRow label={<span className="text-zinc-100">all findings</span>} c={f.all} />
        </tbody>
      </table>
      <table className="w-full text-left text-sm tabular-nums">
        <FeedbackHead first="Severity" />
        <tbody>
          {(['critical', 'warning', 'info'] as const).map((s) => (
            <FeedbackRow key={s} label={s} c={f.by_severity[s] ?? empty} />
          ))}
        </tbody>
      </table>
      <p className="text-[11px] text-zinc-500">
        The useful share is of the reviewed findings. An anomaly marked noise, or an expected finding marked useful, is
        a verdict the model got wrong.
      </p>
    </div>
  )
}

function Stat({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="flex items-baseline justify-between gap-4 border-t border-zinc-800/70 py-1.5 first:border-t-0">
      <dt className="text-zinc-400">{label}</dt>
      <dd className="text-right text-zinc-100 tabular-nums">{children}</dd>
    </div>
  )
}

const spreadText = (s: Spread, f: (v: number) => string) =>
  s.count ? `${f(s.median)} median, ${f(s.p90)} at the 90th percentile` : '—'

function TriagePanel({ o }: { o: Overview }) {
  const tr = o.triage
  const v = tr.verifier
  const causes = v.causes_kept + v.causes_dropped
  // Costs show where any triage had one: at llm.prices, or as the provider reported.
  const costed = tr.cost.count > 0
  const cost = (c: number) => formatCost(c, o.spend?.currency)
  return (
    <div className="space-y-4">
      <dl className="text-sm">
        <Stat label="From a candidate to its verdict">{spreadText(tr.time_to_verdict, seconds)}</Stat>
        <Stat label="Tokens a triage">{spreadText(tr.tokens, formatCount)}</Stat>
        {costed && <Stat label="Cost a triage">{spreadText(tr.cost, cost)}</Stat>}
        <Stat label="Tool calls a triage">{spreadText(tr.tool_calls, formatCount)}</Stat>
        <Stat label={costed ? 'LLM requests, tokens, cost' : 'LLM requests, tokens'}>
          {formatCount(tr.requests)}, {formatCount(tr.total_tokens)}
          {costed && <>, {cost(tr.total_cost)}</>}
        </Stat>
        {o.spend && (
          <Stat label="Triage this month">
            {cost(o.spend.month_so_far)} so far; {cost(o.spend.month)} for the month at the last week&apos;s rate
            {o.spend.unpriced > 0 && (
              <span className="text-amber-300">
                ; {o.spend.unpriced} {o.spend.unpriced === 1 ? 'judgement' : 'judgements'} without a cost
              </span>
            )}
          </Stat>
        )}
        <Stat label="Judged again as signals joined">
          {formatCount(tr.again)}
          {tr.again > 0 && (
            <span className="text-zinc-400">
              ; {tr.to_notify} began to notify, {tr.to_quiet} stopped
            </span>
          )}
        </Stat>
        <Stat label="Causes the verifier dropped">
          {causes ? `${v.causes_dropped} of ${causes} (${percent(v.causes_dropped / causes)})` : '—'}
        </Stat>
        <Stat label="Citations it added, severities it lowered">
          {v.citations_added}, {v.severity_lowered}
        </Stat>
      </dl>
      <div>
        <h3 className="mb-5 text-xs text-zinc-500">Tokens a day</h3>
        <ColumnChart
          title="Tokens the LLM used a day"
          columns={o.daily.map((d) => ({ day: d.day, values: { tokens: d.tokens } }))}
          series={tokenSeries}
          maxLabels={5}
        />
      </div>
      {costed && (
        <div>
          <h3 className="mb-5 text-xs text-zinc-500">Cost a day</h3>
          <ColumnChart
            title="What triage cost a day"
            columns={o.daily.map((d) => ({ day: d.day, values: { cost: d.cost } }))}
            series={costSeries}
            maxLabels={5}
          />
        </div>
      )}
    </div>
  )
}

/** How each prompt version did on what really ran: the offline comparison `detective eval` makes, from the store. */
function PromptTable({ o }: { o: Overview }) {
  const costed = o.by_prompt.some((p) => p.cost.count > 0)
  return (
    <div className="overflow-x-auto">
      <table className="w-full text-left text-sm whitespace-nowrap tabular-nums">
        <thead className="text-xs text-zinc-500">
          <tr>
            <th className="py-1 pr-4 font-medium">Prompt</th>
            <th className="py-1 pr-4 text-right font-medium">Findings</th>
            <th className="py-1 pr-4 text-right font-medium">Would notify, a day</th>
            <th className="py-1 pr-4 text-right font-medium">Useful share</th>
            <th className="py-1 pr-4 text-right font-medium">Noise</th>
            <th className="py-1 pr-4 text-right font-medium">Wrong cause</th>
            <th className="py-1 pr-4 text-right font-medium">Tokens</th>
            {costed && <th className="py-1 pr-4 text-right font-medium">Cost</th>}
            <th className="py-1 pr-4 text-right font-medium">Tool calls</th>
            <th className="py-1 pr-4 text-right font-medium">To a verdict</th>
            <th className="py-1 text-right font-medium">Causes dropped</th>
          </tr>
        </thead>
        <tbody>
          {o.by_prompt.map((p) => {
            const causes = p.causes_kept + p.causes_dropped
            return (
              <tr key={p.prompt} className="border-t border-zinc-800/70 text-zinc-100">
                <td className="py-1.5 pr-4 font-mono text-zinc-300">{p.prompt}</td>
                <td className="py-1.5 pr-4 text-right">{formatCount(p.findings)}</td>
                <td className="py-1.5 pr-4 text-right">{perDay(p.would_notify_per_day)}</td>
                <td className="py-1.5 pr-4 text-right">{usefulShare(p.feedback)}</td>
                <td className="py-1.5 pr-4 text-right">{p.feedback.noise}</td>
                <td className="py-1.5 pr-4 text-right">{p.feedback['wrong-cause']}</td>
                <td className="py-1.5 pr-4 text-right">{p.tokens.count ? formatCount(p.tokens.median) : '—'}</td>
                {costed && (
                  <td className="py-1.5 pr-4 text-right">
                    {p.cost.count ? formatCost(p.cost.median, o.spend?.currency) : '—'}
                  </td>
                )}
                <td className="py-1.5 pr-4 text-right">{p.tool_calls.count ? p.tool_calls.median : '—'}</td>
                <td className="py-1.5 pr-4 text-right">
                  {p.time_to_verdict.count ? seconds(p.time_to_verdict.median) : '—'}
                </td>
                <td className="py-1.5 text-right">{causes ? percent(p.causes_dropped / causes) : '—'}</td>
              </tr>
            )
          })}
        </tbody>
      </table>
      <p className="mt-2 text-[11px] text-zinc-500">
        Each finding counts for the version that judged it last. Would notify a day is over the time the version was in
        use; tokens, cost, tool calls and the time to a verdict are medians.
      </p>
    </div>
  )
}

function NoiseTable({ sources, kind }: { sources: NoiseSource[]; kind: 'signal' | 'entity' }) {
  if (sources.length === 0) return <p className="text-xs text-zinc-500">No candidates in this period.</p>
  return (
    <div className="overflow-x-auto">
      <table className="w-full text-left text-sm tabular-nums">
        <thead className="text-xs text-zinc-500">
          <tr>
            <th className="py-1 pr-4 font-medium">{kind === 'signal' ? 'Signal' : 'Entity'}</th>
            <th className={num}>Candidates</th>
            <th className={num}>Would notify</th>
            <th className={num}>Useful</th>
            <th className={num}>Noise</th>
            <th className={`${num} pr-0`}>Not reviewed</th>
          </tr>
        </thead>
        <tbody>
          {sources.map((s) => (
            <tr key={s.name} className="border-t border-zinc-800/70 text-zinc-100">
              <td className="py-1.5 pr-4 font-mono text-xs [overflow-wrap:anywhere] text-zinc-300">{s.name}</td>
              <td className="py-1.5 pr-4 text-right">{formatCount(s.candidates)}</td>
              <td className="py-1.5 pr-4 text-right">{s.would_notify}</td>
              <td className="py-1.5 pr-4 text-right">{s.feedback.useful}</td>
              <td className="py-1.5 pr-4 text-right">{s.feedback.noise + s.feedback['wrong-cause']}</td>
              <td className="py-1.5 text-right text-zinc-500">{s.feedback.none}</td>
            </tr>
          ))}
        </tbody>
      </table>
      <p className="mt-2 text-[11px] text-zinc-500">
        {kind === 'signal'
          ? 'Every candidate a signal took part in. Many candidates, mostly noise: the signal to tune first.'
          : 'By each candidate’s main entity.'}{' '}
        Noise includes wrong cause.
      </p>
    </div>
  )
}

/** The candidates by the part the learned models' signals played in them, against those without them. */
function MetricMLValueTable({ v }: { v: MetricMLValue }) {
  const rows: [ReactNode, Involvement][] = [
    ['opened alone', v.alone],
    ['opened, others joined', v.led],
    ['joined another detector’s', v.joined],
    [<span className="text-zinc-500">without them</span>, v.without],
  ]
  return (
    <div className="overflow-x-auto">
      <table className="w-full text-left text-sm tabular-nums">
        <thead className="text-xs text-zinc-500">
          <tr>
            <th className="py-1 pr-4 font-medium">Candidates the learned models</th>
            <th className={num}>Candidates</th>
            <th className={num}>Findings</th>
            <th className={num}>Anomalies</th>
            <th className={num}>Would notify</th>
            <th className={num}>Useful</th>
            <th className={num}>Noise</th>
            <th className={num}>Not reviewed</th>
            <th className={`${num} pr-0`}>Useful share</th>
          </tr>
        </thead>
        <tbody>
          {rows.map(([label, r], i) => (
            <tr key={i} className="border-t border-zinc-800/70 text-zinc-100">
              <td className="py-1.5 pr-4 text-zinc-300">{label}</td>
              <td className="py-1.5 pr-4 text-right">{formatCount(r.candidates)}</td>
              <td className="py-1.5 pr-4 text-right">{formatCount(r.findings)}</td>
              <td className="py-1.5 pr-4 text-right">{formatCount(r.anomalies)}</td>
              <td className="py-1.5 pr-4 text-right">{formatCount(r.would_notify)}</td>
              <td className="py-1.5 pr-4 text-right">{r.feedback.useful}</td>
              <td className="py-1.5 pr-4 text-right">{r.feedback.noise + r.feedback['wrong-cause']}</td>
              <td className="py-1.5 pr-4 text-right text-zinc-500">{r.feedback.none}</td>
              <td className="py-1.5 text-right text-zinc-300">{usefulShare(r.feedback)}</td>
            </tr>
          ))}
        </tbody>
      </table>
      <p className="mt-2 text-[11px] text-zinc-500">
        Candidates that started in the period, by the part the learned models’ signals played in them;{' '}
        {formatCount(v.signals)} of their signals took part, {formatCount(v.promoted)} of them promoted to open
        candidates of their own. Those opened alone are what nothing else found; compare their useful share with the
        candidates without them. Noise includes wrong cause.
      </p>
    </div>
  )
}

// RuleNote says when people's noise feedback suggests a suppression rule for a problem, or one more label would.
function RuleNote({ p, rules }: { p: RecurringProblem; rules?: RulesReport }) {
  const suggested = rules?.suggestions.find((s) => s.fingerprints.includes(p.fingerprint))
  const almost = rules?.almost.find((a) => a.fingerprints.includes(p.fingerprint))
  const to = (problem: string) => ({ pathname: '/rules', hash: encodeURIComponent(problem) })
  if (suggested)
    return (
      <Link to={to(suggested.problem)} className="block text-[11px] text-amber-300 hover:text-amber-200">
        a suppression rule is suggested →
      </Link>
    )
  if (almost)
    return (
      <Link to={to(almost.problem)} className="block text-[11px] text-zinc-400 hover:text-zinc-200">
        one more noise label suggests a rule →
      </Link>
    )
  return null
}

function ProblemsTable({ o, tz }: { o: Overview; tz: string }) {
  const rules = useRules()
  if (o.noise.problems.length === 0)
    return <p className="text-xs text-zinc-500">No problem was found more than once in this period.</p>
  return (
    <div className="overflow-x-auto">
      <table className="w-full text-left text-sm tabular-nums">
        <thead className="text-xs text-zinc-500">
          <tr>
            <th className="py-1 pr-4 font-medium">Latest finding</th>
            <th className="w-px py-1 pr-4 font-medium whitespace-nowrap">Last</th>
            <th className={num}>Findings</th>
            <th className={num}>Would notify</th>
            <th className={num}>Useful</th>
            <th className={num}>Noise</th>
            <th className={`${num} pr-0`}>Not reviewed</th>
          </tr>
        </thead>
        <tbody>
          {o.noise.problems.map((p) => (
            <tr key={p.fingerprint} className="border-t border-zinc-800/70 text-zinc-100">
              <td className="py-1.5 pr-4">
                <Link to={`/findings/${p.short_id}`} className="hover:text-indigo-200">
                  {p.title}
                </Link>
                <span className="block font-mono text-[11px] [overflow-wrap:anywhere] text-zinc-500">
                  {p.fingerprint}
                </span>
                <RuleNote p={p} rules={rules.data} />
              </td>
              <td className="py-1.5 pr-4 whitespace-nowrap text-zinc-400">{formatDay(p.last, tz)}</td>
              <td className="py-1.5 pr-4 text-right">{p.findings}</td>
              <td className="py-1.5 pr-4 text-right">{p.would_notify}</td>
              <td className="py-1.5 pr-4 text-right">{p.feedback.useful}</td>
              <td className="py-1.5 pr-4 text-right">{p.feedback.noise + p.feedback['wrong-cause']}</td>
              <td className="py-1.5 text-right text-zinc-500">{p.feedback.none}</td>
            </tr>
          ))}
        </tbody>
      </table>
      <p className="mt-2 text-[11px] text-zinc-500">
        The same signal on the same thing, whichever detector found it. Noise includes wrong cause.
      </p>
    </div>
  )
}
