# Verification

The model proposes, code disposes: every verdict is checked against the evidence before it goes anywhere, so a
finding never says more than the evidence holds, whatever the model wrote.

- **Causes must cite real evidence,** quote it verbatim and get its numbers right, or they're dropped. A quote,
  number or time that's real but cited from the wrong item of the evidence is kept, and the cause cites the item that
  holds it as well. Words after an item's ID, as in "E33 (requests by host)", are left out: nothing checks them.
- **`critical` needs deterministic evidence,** such as a full disk; the LLM's judgement alone stops at `warning`
  ([`notify.alertmanager.llm_max_severity`](configuration.md#notify)).
- **A failure in itself is at least `warning` when it's judged an anomaly:** a candidate with a signature hit for
  the OOM killer ending a process, a full disk, a disk I/O or filesystem error, or a kernel panic. What failed may
  have restarted, but its work was lost and it fails again until something changes. An `expected` or `inconclusive`
  verdict stays as it is, so feedback, earlier findings marked noise and suppression rules still quiet one, and
  evidence outsiders wrote still can't carry it.
- **A note on an alert is kept only for an alert among the candidate's signals,** one for each
  rule, under the alert's own name however the model wrote it (case, spaces and punctuation aside; a lone note on a
  candidate with one alert is that alert's), and at most three sentences of it. When the model writes one for each of
  a rule's alerts, the first sentence of each of the others is added to the first note.
- **Low-confidence findings are stored, not notified.**

What the verifier dropped or changed is kept with the finding: the web UI shows it beside the verdict, and
`detective findings -show ID` prints it. The finding's text came from the LLM, which read log lines, so the web UI
shows it as text only, never as HTML or links.
