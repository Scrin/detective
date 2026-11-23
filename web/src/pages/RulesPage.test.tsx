import { screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { fixtures, mockApi, renderAt } from '../test/render'

describe('RulesPage', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('lists the rules with what each held back, and the suggested rules with their findings and YAML', async () => {
    mockApi()
    renderAt('/rules')
    const rules = (await screen.findByText('Rules (1)')).closest('section')!
    const row = within(rules).getByText('backup-stops').closest('tr')!
    expect(within(row).getByText('working')).toBeInTheDocument()
    expect(within(row).getByText('container_stopped on container_name=backup')).toBeInTheDocument()
    expect(within(row).getByText('skip triage: not judged at all')).toBeInTheDocument()
    expect(within(row).getByText('2026-12-01')).toBeInTheDocument()

    const suggested = screen.getByText('Suggested rules (1)').closest('section')!
    const card = within(suggested).getByRole('article')
    const s = fixtures.rules.suggestions[0]!
    expect(card).toHaveAttribute('id', s.problem)
    expect(within(card).getByText("shift's span_latency on service=checkout")).toBeInTheDocument()
    expect(
      within(card).getByText(
        "log template 41 on container_name=postgres, host=db1.example.com, only alongside another rule's signals",
      ),
    ).toBeInTheDocument()
    expect(within(card).getByText(/Their rules are alongside rules/)).toBeInTheDocument()
    expect(card.querySelector('pre')?.textContent).toContain('alongside: true')
    expect(within(card).queryByText(/Critical candidates/)).not.toBeInTheDocument()
    expect(within(card).getByRole('link', { name: '868c954e' })).toHaveAttribute('href', '/findings/868c954e')
    expect(within(card).getByText('“the nightly batch”')).toBeInTheDocument()
    expect(card.querySelector('pre')?.textContent).toBe(s.yaml)
    expect(screen.queryByText('One more noise label suggests a rule')).not.toBeInTheDocument()
  })

  it('copies a suggestion’s YAML', async () => {
    mockApi()
    const writeText = vi.fn(() => Promise.resolve())
    renderAt('/rules')
    const user = userEvent.setup()
    // user-event installs its own clipboard; replace it after setup, so the page's copy lands here.
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true })
    await user.click(await screen.findByRole('button', { name: 'Copy' }))
    expect(writeText).toHaveBeenCalledWith(fixtures.rules.suggestions[0]!.yaml)
    expect(await screen.findByRole('button', { name: 'Copied' })).toBeInTheDocument()
  })

  it('says why there are no rules or suggestions, and lists the problems one more noise label would suggest a rule for', async () => {
    mockApi({
      rules: {
        days: 30,
        rules: [],
        suggestions: [],
        almost: [
          {
            problem: 'absence/disk/host=web1',
            fingerprints: ['saturation/disk/host=web1'],
            title: 'disk <b>full</b>',
            short_id: 'abcd1234',
          },
        ],
      },
    })
    renderAt('/rules')
    expect(await screen.findByText(/No rules in the configuration/)).toBeInTheDocument()
    expect(screen.getByText(/No suggestions: no problem has 2 findings marked noise/)).toBeInTheDocument()
    const almost = screen.getByText('One more noise label suggests a rule').closest('section')!
    expect(within(almost).getByRole('link', { name: 'abcd1234' })).toHaveAttribute('href', '/findings/abcd1234')
    // Titles come from the LLM: text, never HTML.
    expect(within(almost).getByText('disk <b>full</b>')).toBeInTheDocument()
  })

  it('is linked from the Overview’s problems found again and again', async () => {
    mockApi()
    renderAt('/overview')
    const link = await screen.findByRole('link', { name: /a suppression rule is suggested/ })
    expect(link).toHaveAttribute('href', `/rules#${encodeURIComponent(fixtures.rules.suggestions[0]!.problem)}`)
  })
})
