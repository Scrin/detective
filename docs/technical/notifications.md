# Notifications and feedback

A verified finding is stored, shown as a Grafana annotation and, when it's worth someone's attention, sent to
Alertmanager, which routes it like any other alert. People's feedback on findings then tunes what comes next.

## Shadow mode

[`notify.shadow`](configuration.md#notify) is on by default: findings are stored and annotated in Grafana, but
nothing goes to Alertmanager. Start with it on, review what Detective finds in the [web UI](web-ui.md), and turn it
off once the findings are worth notifying. The overview shows how many findings a day would notify, and how many of
those were useful. A finding records the alert it would have had, and when that would have been resolved, as below.

## Alertmanager

Outside shadow mode, an anomaly at `notify.alertmanager.min_severity` or above, and not of low confidence, goes to every
configured [Alertmanager](https://prometheus.io/docs/alerting/latest/alertmanager/), up to `max_per_day` a day, and is
sent again while it's open.

- **Judged again:** the alert follows the latest judgement. A finding judged again that becomes notifiable notifies
  then; one judged again at another severity moves its alert to it; one judged again as no longer notifiable
  (harmless, below `min_severity`, of low confidence, or quieted by a suppression rule) has its alert resolved at
  once, and the resolve's summary and description say why, such as "Judged again as expected, info: …", so the
  message your receiver sends for it explains itself. Judged notifiable once more, it notifies again, as a new alert
  that counts towards `max_per_day`.
- **Checked daily:** a finding whose alert has fired `rejudge_after` (24 hours by default) since its last judgement is
  [judged again](triage.md#judged-again), without new signals, so an alert doesn't fire for days on a judgement made
  at its start; judged no longer notifiable, its alert is resolved, saying "Checked again as expected, …". Each check
  is a triage, at what a judgement costs.
- **Marked noise:** [noise feedback](#feedback) on a finding resolves its alert at the next evaluation, saying "Marked
  noise in Detective", and holds the candidate back at that severity: judged again no more severe, it stays quiet;
  judged more severe, such as critical after a warning marked noise, it notifies, as new evidence.
- **The daily cap:** a finding over `max_per_day` is held back, and notifies once the cap has room, the most severe
  first, if it still qualifies and nobody marked it noise; its description says how late it is. The cap counts the
  last 24 hours' notifications, across restarts.
- **Retries:** a notification that fails to send is tried again each evaluation, until it goes or its candidate ends.
- **Untriaged:** a candidate critical on its own evidence, such as a disk about to fill, that the LLM hasn't judged
  within 30 minutes notifies as `untriaged` at `critical`; its triage goes on, and its verdict follows as a judgement
  again does: a harmless one resolves the alert ("Triaged as expected, …").
- **Resolving:** alerts are sent with an `endsAt` an hour ahead and again each evaluation, so a restart or a slow
  deploy doesn't resolve them; a finding that ends is resolved at once, as is one judged again or marked noise as
  above. A resolve Alertmanager doesn't take isn't tried again: the alert is no longer sent, so it lapses within the
  hour. `detective_notifications_resolved_total` counts the resolves by reason, and the finding's page in the web UI
  says when its alert was resolved, and why.
- **Alerts from your rules:** with [`alerts`](alerts.md), the judgement of a candidate an alert joined goes beside the
  alert as a `DetectiveEnrichment`, whatever its verdict ([the enrichment](alerts.md#the-enrichment)); the finding
  doesn't notify on its own when one of the alerts is at least as severe as its verdict.

**What an alert carries:**

- labels: `alertname=DetectiveFinding`, the severity, the entity's labels and a short `finding` ID;
- annotations: the title, a description with the causes, the triage's `trace_id`, an `explore_url` that opens the
  finding's primary signal in Grafana's Explore (narrowed to its series), and, with `server.external_url`, a
  `finding_url` to its page in the web UI, which is also the alert's `generatorURL`.

Severities are `critical`, `warning` and `info`; `notify.alertmanager.severity_labels` maps them to the values your
routing uses, and `extra_labels` adds labels of your own, such as `source: detective`.

## Grafana annotations

Each candidate and its finding are written as an annotation in Grafana, tagged `detective`
([`notify.grafana_annotations`](configuration.md#notify)). They belong to the organisation, not to one dashboard, so a
dashboard shows them once it has an
[annotation query](https://grafana.com/docs/grafana/latest/visualizations/dashboards/build-dashboards/annotate-visualizations/)
for them: in the dashboard's settings, under Annotations, add one with the Grafana datasource, filtered by tags, with
the tag `detective`.

- **Their life:** a candidate's annotation is created when it opens, updated as signals join it and when it's judged,
  and given its end when it ends. Annotations of held-back candidates carry the tags `suppressed` and
  `suppressed:<name>`.
- **When Grafana refuses:** a write Grafana doesn't take is tried again each evaluation, as the candidate is then, for
  up to an hour (`detective_annotations_unwritten`); a credential Grafana refuses turns annotations off until a
  restart, with an ERROR that says so. The Status page says so in either case.
- **The credential:** writing annotations needs an Editor token in Grafana OSS
  ([`sources.grafana.annotations_http_config`](configuration.md#sourcesgrafana)). The Editor role can also change every
  dashboard in the org, so give it a
  [service account](https://grafana.com/docs/grafana/latest/administration/service-accounts/) of its own; where
  Grafana's role-based access allows it (Enterprise, Cloud), a role with only the annotation permissions is enough.
- **A second Detective,** such as a test instance sharing the organisation, can leave annotations to the first with
  `notify.grafana_annotations.disabled`, and still read them as changes.

## Feedback

People mark a finding `useful`, `noise` or `wrong-cause`, with an optional note, in the [web UI](web-ui.md), with
[`detective feedback`](cli.md) or through the [API](api.md#findings-and-candidates). Triage of the same problem later,
the same signal on the same thing by any detector, sees the label and the note of the latest three findings that have
one. The note goes to the LLM [masked](redaction.md) like all it gets, but masks don't catch everything, such as a
person's name, so leave out what the LLM's provider shouldn't see. Feedback is also what
[`detective eval`](tuning.md#comparing-models-and-prompts) scores models and prompts against, and what suggests
suppression rules. On a wrong cause, the note is the place for the real one, if you know it: later triage sees it, and
`detective eval` shows it beside a model's new explanation of the same finding.

Noise also acts at once on a finding that notified, or would have in shadow mode: `detective run` reads the feedback on
its open findings each evaluation, wherever it was given, resolves the finding's alert and holds its candidate back at
that severity ([Alertmanager](#alertmanager)). Changed to `useful` or `wrong-cause` before the finding is judged again,
the noise is undone, and the alert fires again if the judgement still notifies. `wrong-cause` and `useful` change
nothing else: the problem is real.

## Suppression rules

Problems people have judged not worth their attention again can be held back by rules in the configuration
([`suppress`](configuration.md#suppress)): a log template, a signal, or every signal on the entities its labels pick,
such as a sandbox host.

- **Actions:** `quiet` (judged, never notifies, and the finding says which rule quieted it) or `skip_triage` (not
  judged, so no LLM cost; stored and annotated as suppressed), each until a date. A month ahead is a good start; renew
  a rule on purpose if the noise is still noise.
- **Whole candidates only:** a candidate is held back only when every signal in it that can open a candidate matches a
  rule, at least one of them a rule without `alongside`, so a real problem next to known noise is triaged and notifies
  as usual; and never a critical one, unless the rule says so.
- **`alongside`:** a rule for signals that joined a problem people judged noise matches them only next to a signal a
  rule without `alongside` matches, in the same candidate: never alone, and never marked as known noise for triage,
  since people judged the problem, not them.
- **Known noise:** triage sees a rule's `reason` on a matching signal in a candidate that isn't held back.
- **Later:** a candidate held back by `skip_triage` is triaged after all once a signal no rule matches joins it, or its
  rule ends. Of several rules matching one candidate, `quiet` wins over `skip_triage`.
- **Visible:** the web UI names the rule on what it held back, `detective_suppressed_total` counts it, and the
  annotations carry the tags `suppressed` and `suppressed:<name>`. At start the log names each rule that has ended
  (NOTICE `suppression rule ended`), and `detective check` lists each rule with what it covers in words, such as
  "every signal on host=dev1", and warns about rules ending within a week and those that have ended.

**Suggested from feedback.** The web UI's Rules page and [`detective rules`](cli.md) list each rule with what it held
back in the last 30 days, and the rules the feedback of those days suggests:

- a problem (the same signal on the same thing, whichever detector found it) with two findings marked noise, and none
  useful or of the wrong cause, gets the narrowest rules that hold back its candidates marked noise, as YAML to add:
  a rule for each log template on each entity, and one for the other signals on each entity, with their names;
- as a candidate is held back only when every signal in it matches a rule, a signal that joined the problem's
  candidates gets a rule too, unless a working rule matches it already: an `alongside` one, so it's held back only
  next to the problem's own signal, and a real problem it turns up in is judged without a known-noise mark on it;
- the rules are `skip_triage` when every finding of the problem was judged expected, otherwise `quiet`, until 30 days
  ahead, and never `critical`: the suggestion says when some of the candidates were critical;
- a problem with one noise label is listed as one more label away.

`detective rules -suggest` prints only the suggested YAML. Nothing is added by itself: read the findings behind a
suggestion before adding it.
