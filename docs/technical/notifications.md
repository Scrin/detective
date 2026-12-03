# Notifications and feedback

A verified finding is stored, shown as a Grafana annotation and, when it's worth someone's attention, sent to
Alertmanager, which routes it like any other alert. People's feedback on findings then tunes what comes next.

## Shadow mode

[`notify.shadow`](configuration.md#notify) is on by default: findings are stored and annotated in Grafana, but
nothing goes to Alertmanager. Start with it on, review what Detective finds in the [web UI](web-ui.md), and turn it
off once the findings are worth notifying. The overview shows how many findings a day would notify, and how many of
those were useful.

## Alertmanager

Outside shadow mode, an anomaly at `notify.alertmanager.min_severity` or above, and not of low confidence, goes to
every configured Alertmanager, up to `max_per_day` a day, and is sent again while it's open.

- **Judged again:** a finding judged again that becomes notifiable notifies then; one judged again at another
  severity moves its alert to it; one judged again lower keeps its alert until its candidate ends.
- **Retries:** a notification that fails to send is tried again each evaluation, until it goes or its candidate ends.
- **Untriaged:** a candidate critical on its own evidence, such as a disk about to fill, that the LLM hasn't judged
  within 30 minutes notifies as `untriaged` at `critical`; its triage goes on, and its verdict follows as a judgement
  again does.
- **Resolving:** alerts are sent with an `endsAt` an hour ahead and again each evaluation, so a restart or a slow
  deploy doesn't resolve them; a finding that ends is resolved at once.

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
dashboard shows them once it has an annotation query for them: in the dashboard's settings, under Annotations, add
one with the Grafana datasource, filtered by tags, with the tag `detective`. Annotations need a Grafana token that can
write them.

## Feedback

People mark a finding `useful`, `noise` or `wrong-cause`, with an optional note, in the web UI, with
[`detective feedback`](cli.md) or through the API. Triage of the same problem later, the same signal on the same thing
by any detector, sees the label, not the note. Feedback is also what [`detective eval`](tuning.md) scores models and
prompts against, and what suggests suppression rules.

## Suppression rules

Problems people have judged not worth their attention again can be held back by rules in the configuration
([`suppress`](configuration.md#suppress)): a log template, a signal, or every signal on the entities its labels pick,
such as a sandbox host.

- **Actions:** `quiet` (judged, never notifies) or `skip_triage` (not judged, so no LLM cost), each until a date.
- **Whole candidates only:** a candidate is held back only when every signal in it matches a rule, so a real problem
  next to known noise is triaged and notifies as usual; and never a critical one, unless the rule says so.
- **Visible:** the web UI names the rule on what it held back, `detective_suppressed_total` counts it, and
  `detective check` warns as a rule nears its end.
- **Suggested from feedback:** two findings of a problem marked noise, and none useful, and the Rules page and
  [`detective rules`](cli.md) offer the narrowest rules that hold its candidates back.
