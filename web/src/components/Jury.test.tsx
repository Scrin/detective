import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, expect, it } from 'vitest'
import type { JuryView } from '../api/types'
import { fixtures } from '../test/render'
import Jury from './Jury'

describe('Jury', () => {
  it('says a level anomaly is one, with the level count first, not as a shape vote of none', () => {
    const view: JuryView = {
      ...fixtures.jury,
      anomalous: true,
      verdict: { kmeans: false, level: true, voters: 11, agree: 0, level_agree: 11 },
    }
    render(<Jury view={view} tz="UTC" />)
    const fan = screen.getByRole('img', { name: /models: anomaly/ })
    expect(fan).toHaveAccessibleName('11 of 18 models: anomaly, level: 11/11 out of range, shape: 0/11 past bar')
    expect(screen.getByRole('region', { name: 'Jury' })).toHaveTextContent('unusual by: level')
    expect(screen.getByText('11 models judge this series')).toBeInTheDocument()
  })

  it('explains how it decides, on asking', async () => {
    render(<Jury view={fixtures.jury} tz="UTC" />)
    expect(screen.queryByText(/stays flat is unusual in level/)).not.toBeInTheDocument()
    await userEvent.click(screen.getByRole('button', { name: 'How it decides' }))
    expect(screen.getByText(/stays flat is unusual in level/)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Hide how it decides' })).toHaveAttribute('aria-expanded', 'true')
  })
})
