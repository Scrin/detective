import { useEffect, useId, useRef, useState } from 'react'
import type { WallDisplay, WallLayout } from '../api/types'
import { groupTitle, noGrouping, shows, toggleGroup } from '../lib/wall'

// The LED wall's controls: what it's grouped by, job's at first, another label most series carry, or nothing, one
// block of every series; and which groups it shows, the series without the label one of them. Values and labels come
// from the stack, so they're shown as text only.

/** Above this many groups, the list has a search. */
const searchFrom = 8

const control =
  'rounded-md bg-slate-900/80 px-2 py-1 text-xs text-slate-200 ring-1 ring-slate-700/60 hover:ring-slate-500/70 focus:ring-violet-400/70 focus:outline-none'

/** The groups shown, as a button that opens their list: a checkbox each, "only" to show it alone, and "All". */
function GroupPicker({
  layout,
  display,
  onChange,
}: {
  layout: WallLayout
  display: WallDisplay
  onChange: (d: WallDisplay) => void
}) {
  const [open, setOpen] = useState(false)
  const [q, setQ] = useState('')
  const box = useRef<HTMLDivElement>(null)
  const list = useId()
  useEffect(() => {
    if (!open) return
    const away = (e: MouseEvent) => {
      if (box.current && !box.current.contains(e.target as Node)) setOpen(false)
    }
    const esc = (e: KeyboardEvent) => e.key === 'Escape' && setOpen(false)
    document.addEventListener('mousedown', away)
    document.addEventListener('keydown', esc)
    return () => {
      document.removeEventListener('mousedown', away)
      document.removeEventListener('keydown', esc)
    }
  }, [open])
  const values = layout.values
  const label = layout.group_by
  const shown = values.filter((v) => shows(display.only, v.value)).length
  const needle = q.trim().toLowerCase()
  const found = needle ? values.filter((v) => groupTitle(label, v.value).toLowerCase().includes(needle)) : values
  const set = (only: string[] | undefined) => onChange({ group: display.group, only })
  return (
    <div ref={box} className="relative">
      <button
        type="button"
        className={control}
        aria-expanded={open}
        aria-controls={list}
        onClick={() => setOpen(!open)}
      >
        {display.only === undefined ? `every ${label}` : `${shown} of ${values.length} ${label} values`}
        <svg aria-hidden viewBox="0 0 10 6" className="ml-1.5 inline size-2.5 text-slate-500">
          <path d="M1 1l4 4 4-4" fill="none" stroke="currentColor" strokeWidth={1.5} />
        </svg>
      </button>
      {open && (
        <div
          id={list}
          role="group"
          aria-label={`The ${label} values shown`}
          className="absolute top-full right-0 z-20 mt-1 w-72 max-w-[calc(100vw-2rem)] rounded-lg bg-slate-950/95 p-2 text-xs shadow-2xl ring-1 shadow-black/60 ring-slate-700/70 backdrop-blur"
        >
          <div className="mb-1.5 flex items-center gap-2">
            {values.length > searchFrom && (
              <input
                value={q}
                onChange={(e) => setQ(e.target.value)}
                placeholder={`Find a ${label}`}
                aria-label={`Find a ${label}`}
                className="min-w-0 flex-1 rounded-md bg-slate-900 px-2 py-1 text-slate-200 ring-1 ring-slate-700/60 placeholder:text-slate-600 focus:ring-violet-400/70 focus:outline-none"
              />
            )}
            <button
              type="button"
              onClick={() => set(undefined)}
              disabled={display.only === undefined}
              className="ml-auto rounded px-2 py-1 text-violet-300 hover:bg-slate-800 disabled:text-slate-600 disabled:hover:bg-transparent"
            >
              All
            </button>
          </div>
          <ul className="max-h-72 overflow-y-auto">
            {found.map((v) => {
              const title = groupTitle(label, v.value)
              return (
                <li key={v.value} className="group flex items-center gap-2 rounded px-1 hover:bg-slate-800/60">
                  <label className="flex min-w-0 flex-1 cursor-pointer items-center gap-2 py-1">
                    <input
                      type="checkbox"
                      checked={shows(display.only, v.value)}
                      onChange={() => set(toggleGroup(values, display.only, v.value))}
                      className="accent-violet-400"
                    />
                    <span className={`truncate ${v.value === '' ? 'text-slate-400 italic' : 'text-slate-200'}`}>
                      {title}
                    </span>
                  </label>
                  <button
                    type="button"
                    onClick={() => set([v.value])}
                    aria-label={`Only ${title}`}
                    className="rounded px-1 text-slate-500 opacity-0 group-hover:opacity-100 hover:text-violet-300 focus:opacity-100"
                  >
                    only
                  </button>
                  <span className="w-14 text-right font-mono text-slate-500 tabular-nums">
                    {v.series.toLocaleString('en')}
                  </span>
                </li>
              )
            })}
            {found.length === 0 && <li className="px-1 py-1 text-slate-500">No {label} matches.</li>}
          </ul>
        </div>
      )}
    </div>
  )
}

/** What the wall is grouped by, and which groups it shows when it is. */
export default function WallControls({
  layout,
  display,
  onChange,
}: {
  layout: WallLayout
  display: WallDisplay
  onChange: (d: WallDisplay) => void
}) {
  const group = display.group ?? ''
  const label = group === noGrouping ? '' : group || 'job'
  const offered = layout.labels.map((l) => l.value)
  // A label from the address that isn't offered, as one too few series carry, is still a choice while it's chosen.
  if (group && group !== noGrouping && !offered.includes(group)) offered.push(group)
  return (
    <div className="flex flex-wrap items-center gap-2 text-xs text-slate-400">
      <label className="flex items-center gap-1.5">
        Group by
        <select value={group} onChange={(e) => onChange({ group: e.target.value || undefined })} className={control}>
          <option value="">job</option>
          {offered.map((l) => (
            <option key={l} value={l}>
              {l}
            </option>
          ))}
          <option value={noGrouping}>nothing</option>
        </select>
      </label>
      {/* The groups are the layout's, so only once it's of the label chosen. */}
      {label && layout.group_by === label && <GroupPicker layout={layout} display={display} onChange={onChange} />}
    </div>
  )
}
