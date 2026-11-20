/**
 * How a series' models judge each sample, in plain words, for whoever reads the jury or a series page. With jury,
 * it names the jury's wedges, bar and rim lamps.
 */
export default function HowModelsDecide({ jury = false }: { jury?: boolean }) {
  return (
    <div className="space-y-1.5 text-xs leading-relaxed text-slate-400">
      <p>Each model learned from 6 hours of this series, and judges every new sample in two ways.</p>
      <ul className="list-disc space-y-1 pl-4">
        <li>
          <span className="font-medium text-amber-300">Shape</span>
          {jury && ' (the wedges)'}: how the series moves, its minute-to-minute changes, against the patterns the model
          learned. A model is past its bar{jury && ', the dashed arc,'} when the movement is more unusual than nearly
          anything it learned from. The shape is unusual when every model is past its bar.
        </li>
        <li>
          <span className="font-medium text-fuchsia-300">Level</span>
          {jury && ' (the lamps on the rim)'}: whether the value is inside the range the model saw, widened by half its
          width. The level is unusual when the value is outside every model&apos;s range. It&apos;s checked once the
          models cover a day.
        </li>
      </ul>
      <p>
        So a step to a new value that then stays flat is unusual in level, not in shape: it moves as it always did
        {jury ? ', and every lamp lights while no wedge passes the bar.' : '.'}
      </p>
      <p>
        The series is anomalous while its newest sample is unusual either way and 3 of its last 4 were. Trainings while
        it&apos;s anomalous keep the old models, so a problem isn&apos;t learned as normal; after a day anomalous, the
        models learn its new normal and it goes calm.
      </p>
    </div>
  )
}
