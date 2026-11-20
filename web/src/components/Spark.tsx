/** A series' newest values against its usual range, small. */
export default function Spark({ values, lo, hi, hot }: { values: number[]; lo: number; hi: number; hot?: boolean }) {
  if (values.length < 2) return null
  const w = 120
  const h = 28
  const min = Math.min(...values, lo)
  const max = Math.max(...values, hi)
  const span = max - min || 1
  const y = (v: number) => h - 2 - ((v - min) / span) * (h - 4)
  const d = values
    .map((v, i) => `${i ? 'L' : 'M'} ${((i / (values.length - 1)) * w).toFixed(1)} ${y(v).toFixed(1)}`)
    .join(' ')
  return (
    <svg viewBox={`0 0 ${w} ${h}`} className="h-7 w-30" preserveAspectRatio="none" aria-hidden>
      <rect x={0} y={y(hi)} width={w} height={Math.max(1, y(lo) - y(hi))} fill="#14b8a6" opacity={0.15} />
      <path
        d={d}
        fill="none"
        stroke={hot ? '#fbbf24' : '#93c5fd'}
        strokeWidth={1.5}
        vectorEffect="non-scaling-stroke"
      />
    </svg>
  )
}
