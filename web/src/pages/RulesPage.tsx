import { useEffect, useState } from 'react'
import { Link, useLocation } from 'react-router'
import { useRules } from '../api/queries'
import type { RuleState, RuleSuggestion, RulesReport } from '../api/types'
import { ErrorBox, Loading, Panel } from '../components/ui'
import { formatAgo, formatShort } from '../lib/format'
import { useNow, useTimezone, useTitle } from '../lib/hooks'

// The suppression rules: those in the configuration, with what each held back lately, and those people's noise
// feedback suggests, as YAML to add. Titles and notes come from the LLM and from people: text only.

const stateStyle: Record<RuleState['state'], string> = {
  working: 'text-emerald-300 ring-emerald-500/40',
  ending: 'text-amber-300 ring-amber-500/40',
  ended: 'text-zinc-400 ring-zinc-600',
}

const actionText: Record<RuleState['action'], string> = {
  quiet: 'quiet: judged, never notifies',
  skip_triage: 'skip triage: not judged at all',
}

function Rules({ r, now, tz }: { r: RulesReport; now: number; tz: string }) {
  if (r.rules.length === 0) {
    return (
      <p className="text-sm text-zinc-400">
        No rules in the configuration. The suggestions below come from findings people marked noise.
      </p>
    )
  }
  return (
    <div className="overflow-x-auto">
      <table className="w-full text-left text-sm">
        <thead className="text-xs text-zinc-500">
          <tr>
            <th className="py-1 pr-4 font-medium">Rule</th>
            <th className="py-1 pr-4 font-medium">Covers</th>
            <th className="py-1 pr-4 text-right font-medium whitespace-nowrap">Held back, {r.days} d</th>
            <th className="py-1 pr-4 text-right font-medium">Quieted</th>
            <th className="py-1 pr-4 font-medium">Last</th>
            <th className="py-1 font-medium">Until</th>
          </tr>
        </thead>
        <tbody>
          {r.rules.map((rule) => (
            <tr key={rule.name} className="border-t border-zinc-800/70 align-top">
              <td className="py-2 pr-4">
                <div className="flex flex-wrap items-center gap-2">
                  <span className="font-mono text-zinc-100">{rule.name}</span>
                  <span className={`rounded px-1.5 text-xs ring-1 ring-inset ${stateStyle[rule.state]}`}>
                    {rule.state}
                  </span>
                </div>
                <div className="mt-0.5 text-xs text-zinc-500">{actionText[rule.action]}</div>
              </td>
              <td className="py-2 pr-4 text-zinc-300">
                {rule.covers}
                {rule.critical && <span className="text-amber-300"> · critical ones too</span>}
                <div className="mt-0.5 text-xs text-zinc-500">{rule.reason}</div>
              </td>
              <td className="py-2 pr-4 text-right font-mono text-zinc-200 tabular-nums">{rule.candidates}</td>
              <td className="py-2 pr-4 text-right font-mono text-zinc-200 tabular-nums">{rule.quieted}</td>
              <td className="py-2 pr-4 whitespace-nowrap text-zinc-400">
                {rule.last ? formatAgo(rule.last, now) : '—'}
              </td>
              <td className="py-2 whitespace-nowrap text-zinc-400" title={formatShort(rule.end, tz)}>
                {rule.until}
              </td>
            </tr>
          ))}
        </tbody>
      </table>
      <p className="mt-2 text-[11px] text-zinc-500">
        A rule holds a candidate back only when every signal in it matches a rule; held back counts those candidates,
        quieted the findings it kept from notifying. A rule that holds nothing back for weeks can go.
      </p>
    </div>
  )
}

function Copy({ text }: { text: string }) {
  const [done, setDone] = useState<'copied' | 'failed'>()
  return (
    <button
      type="button"
      onClick={() => {
        navigator.clipboard.writeText(text).then(
          () => setDone('copied'),
          () => setDone('failed'),
        )
      }}
      className="rounded px-2 py-0.5 text-xs text-violet-300 ring-1 ring-violet-500/40 hover:bg-violet-500/10"
    >
      {done === 'copied' ? 'Copied' : done === 'failed' ? 'Select it to copy' : 'Copy'}
    </button>
  )
}

function Suggestion({ s, tz }: { s: RuleSuggestion; tz: string }) {
  return (
    <article id={s.problem} className="space-y-3 rounded-lg bg-zinc-950/60 p-4 ring-1 ring-zinc-800">
      <header>
        <h3 className="text-zinc-100">{s.title}</h3>
        <p className="mt-0.5 text-sm text-zinc-300">{actionText[s.action]}</p>
      </header>
      <div className="space-y-1 text-sm">
        <ul>
          {s.rules.map((r) => (
            <li key={r.name} className="flex flex-wrap items-baseline gap-x-2">
              <span className="font-mono text-zinc-200">{r.name}</span>
              <span className="text-zinc-400">{r.covers}</span>
            </li>
          ))}
        </ul>
        {s.rules.some((r) => r.alongside) && (
          <p className="text-xs text-zinc-500">
            Other signals joined its candidates, and a candidate is held back only when every signal in it matches a
            rule. Their rules are alongside rules: they hold a signal back only next to another rule’s, never alone, and
            don’t mark it as known noise for triage.
          </p>
        )}
        {s.existing && s.existing.length > 0 && (
          <p className="text-xs text-zinc-500">
            With <span className="font-mono text-zinc-400">{s.existing.join(', ')}</span>, configured already.
          </p>
        )}
        {s.critical ? (
          <p className="text-xs text-amber-300">
            Critical candidates among them: {s.critical}. A rule holds a critical candidate back only with{' '}
            <code>critical: true</code>, which this leaves out; add it only if you mean it.
          </p>
        ) : null}
      </div>
      <ul className="space-y-1 text-sm">
        {s.findings.map((f) => (
          <li key={f.short_id} className="flex flex-wrap items-baseline gap-x-2">
            <Link to={`/findings/${f.short_id}`} className="font-mono text-violet-300 hover:text-violet-200">
              {f.short_id}
            </Link>
            <span className="text-zinc-500">{formatShort(f.start, tz)}</span>
            <span className="text-zinc-400">{f.verdict}</span>
            <span className={f.feedback === 'noise' ? 'text-amber-300' : 'text-zinc-500'}>
              {f.feedback ?? 'not reviewed'}
            </span>
            <span className="text-zinc-300">{f.title}</span>
            {f.note && <span className="text-zinc-500">“{f.note}”</span>}
          </li>
        ))}
      </ul>
      <div>
        <div className="mb-1 flex items-center justify-between gap-2">
          <span className="text-xs text-zinc-500">
            Add under <code className="text-zinc-300">suppress:</code> in Detective’s configuration, then deploy it. It
            works for 30 days; renew it on purpose if the noise is still noise.
          </span>
          <Copy text={s.yaml} />
        </div>
        <pre className="overflow-x-auto rounded bg-zinc-900 px-3 py-2 font-mono text-xs text-zinc-200">{s.yaml}</pre>
      </div>
    </article>
  )
}

export default function RulesPage() {
  const q = useRules()
  const tz = useTimezone()
  const now = useNow(60_000)
  const { hash } = useLocation()
  useTitle('Rules')
  // A link to a suggestion, from the Overview's recurring problems, scrolls to it once it's there.
  useEffect(() => {
    if (!q.data || !hash) return
    document.getElementById(decodeURIComponent(hash.slice(1)))?.scrollIntoView({ block: 'start' })
  }, [q.data, hash])
  if (q.isPending) return <Loading what="the rules" />
  if (q.isError) return <ErrorBox error={q.error} what="the rules" />
  const r = q.data
  return (
    <div className="space-y-5">
      <div>
        <h1 className="text-lg font-semibold text-zinc-50">
          Suppression rules{' '}
          <span className="ml-1 text-sm font-normal text-zinc-500">
            problems people judged not worth their attention again
          </span>
        </h1>
      </div>
      <Panel title={`Rules (${r.rules.length})`}>
        <Rules r={r} now={now} tz={tz} />
      </Panel>
      <Panel title={`Suggested rules (${r.suggestions.length})`}>
        {r.suggestions.length === 0 ? (
          <p className="text-sm text-zinc-400">
            No suggestions: no problem has 2 findings marked noise, and none useful or of the wrong cause, in the last{' '}
            {r.days} days.
          </p>
        ) : (
          <div className="space-y-4">
            {r.suggestions.map((s) => (
              <Suggestion key={s.problem} s={s} tz={tz} />
            ))}
          </div>
        )}
        <p className="mt-3 text-[11px] text-zinc-500">
          Suggestions come from noise feedback alone: a finding marked useful or wrong cause means the problem was real,
          so its problem gets none. Each suggests the narrowest rule that covers the findings, quiet unless every one
          was judged expected.
        </p>
      </Panel>
      {r.almost.length > 0 && (
        <Panel title="One more noise label suggests a rule">
          <ul className="space-y-1 text-sm">
            {r.almost.map((a) => (
              <li key={a.problem} id={a.problem} className="flex flex-wrap items-baseline gap-x-2">
                <Link to={`/findings/${a.short_id}`} className="font-mono text-violet-300 hover:text-violet-200">
                  {a.short_id}
                </Link>
                <span className="text-zinc-300">{a.title}</span>
              </li>
            ))}
          </ul>
        </Panel>
      )}
    </div>
  )
}
