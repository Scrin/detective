# Verification

The model proposes, code disposes: every verdict is checked against the evidence before it goes anywhere, so a
finding never says more than the evidence holds, whatever the model wrote.

- **Causes must cite real evidence,** quote it verbatim and get its numbers right, or they're dropped. A quote,
  number or time cited from the wrong item gains the item that holds it.
- **`critical` needs deterministic evidence,** such as a full disk; the LLM's judgement alone stops at `warning`
  ([`notify.alertmanager.llm_max_severity`](configuration.md#notify)).
- **Low-confidence findings are stored, not notified.**

What the verifier dropped or changed is kept with the finding: the web UI shows it beside the verdict, and
`detective findings -show ID` prints it. The finding's text came from the LLM, which read log lines, so the web UI
shows it as text only, never as HTML or links.
