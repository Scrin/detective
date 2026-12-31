# Investigating alerts

Your alert rules know what you care about; Detective knows what else is going on. With `alerts.enabled`, Alertmanager
sends Detective the alerts its routes choose, and Detective investigates each as part of what it already watches: an
alert on something Detective has a candidate on joins it, and the candidate is [judged again](triage.md) with the
alert among its signals; an alert on a quiet entity opens a candidate of its own, triaged like any other. The
judgement goes back beside the alert, as an [enrichment](#the-enrichment): what's behind it, the probable cause and
links. Detective never silences, changes or answers for the alert itself. It's off by default.

## Setting it up

1. **Turn it on** in Detective's configuration, with a credential of its own for Alertmanager
   ([`alerts`](configuration.md#alerts), [`server.alerts_auth`](configuration.md#server)):

   ```yaml
   alerts:
     enabled: true
   server:
     alerts_auth: { bearer_token_file: /run/secrets/detective_alerts_token }
   ```

2. **Send it alerts from Alertmanager:** a receiver with a `webhook_config` to Detective's `/api/alertmanager`, and a
   route to it that goes on to your usual receivers (`continue: true`), first in the tree so it sees every alert:

   ```yaml
   route:
     routes:
       - receiver: detective
         matchers: ['alertname!~"Detective.*"']
         continue: true
       # your routes as before
   receivers:
     - name: detective
       webhook_configs:
         - url: https://detective.example.com/api/alertmanager
           send_resolved: true
           http_config: { authorization: { credentials_file: /etc/alertmanager/detective_alerts_token } }
   ```

   The route's matchers choose what Detective investigates. Leave Detective's own alert rules out: a stalled Detective
   can't investigate its own stall.

3. **Or from Grafana's alerting:** a webhook contact point with the same URL and an `Authorization` header, and a
   notification policy that sends alerts to it. Grafana sends the same notification, with a few fields more.

4. **Check it:** `detective check` has an "alerts" section saying how the webhook is protected and when an alert was
   last heard of.

Before turning it on, `detective backtest -alerts` replays the alerts your rules fired over the last week, from the
metrics store's `ALERTS` series, and shows which candidates they would have joined or opened; with `-triage N`, what
their enrichments would have said ([Tuning](tuning.md#what-it-would-have-found-detective-backtest)). `ALERTS` has
labels only, so the replay gives each alert the annotations of its rule, read from the metrics store's rules API and
filled in with the alert's labels, as Alertmanager would have sent them; what only the rule's evaluation knew, such as
`$value`, shows as `?`. Each candidate holding alerts is judged when the live loop would have made the judgement that
saw them all: the settle after the last of them joined, as a judgement again.

Without an LLM, alerts still open and join candidates, which the web UI and the API show, untriaged.

## What's taken

- **Every alert of a notification,** firing or resolved, but Detective's own (`DetectiveFinding`,
  `DetectiveEnrichment`), so a route that sends everything to Detective can't loop, and those
  [`alerts.ignore`](configuration.md#alerts) matches, such as `alertname="Watchdog"`.
- **An alert joins** the candidate open on exactly its entity however long ago that started, and other candidates as
  any signal would, when it starts with them on a related entity
  ([Correlation](correlation.md)).
- **An alert becomes a signal:** detector `alert`, named by its `alertname`, on the entity its labels name, as a
  series' would (the `alerts` source of [`entities.sources`](configuration.md#entities), by default the metrics
  source's labels, then the log source's the metrics source lacks). An alert whose labels name no entity, such as one
  whose rule sums them away, is its `alertname`'s: it opens a candidate of its own, or joins one of the same alert.
  The signal's summary is the alert's `summary` and `description` annotations (or `message`), up to 400 characters.
- **When:** an evaluation runs [`detect.lag`](configuration.md#detect) behind the clock, so an alert's signal goes out
  at the first evaluation that reaches its start: about a minute after Alertmanager sends it, besides its
  `group_wait`.
- **At most [`alerts.max_per_day`](configuration.md#alerts) a day** (20 by default, over the last 24 hours) open
  candidates of their own. Beyond it, an alert's signal only joins the candidates open on its entity, so an alert storm
  can't run up the LLM's bill.
- **What triage sees:** the alert's labels and annotations, in the evidence pack's alerts and first among the
  candidate's signals, redacted as everything sent to the LLM is ([Redaction](redaction.md)). The verdict says what's
  behind each alert in a note of its own ([Triage](triage.md)), which is what the enrichment leads with.

## The enrichment

What Detective sends back: for each alert rule on a candidate, an alert of its own, `DetectiveEnrichment`, carrying the
candidate's judgement.

- **Labels:** the labels the rule's alerts on the candidate share, but `alertname` and `severity`; `alert`, the rule's
  name; `finding`, the short ID; `severity`, from [`alerts.enrichment.severity`](configuration.md#alerts) (`info` by
  default, mapped as `notify.alertmanager.severity_labels` says); and `notify.alertmanager.extra_labels`.
- **Annotations:** what the judgement says is behind this alert as `summary`, or the verdict's title when it says
  nothing of it; as `description`, that note, then the whole candidate's title, summary and probable cause;
  `verdict` and `confidence`; `explore_url` and, with `server.external_url`, `finding_url`, also its `generatorURL`.
- **When:** from the first judgement that saw all the rule's alerts on the candidate. An alert that joins a candidate
  already judged has it judged again after the usual three minutes' settle, not the half hour judging again otherwise
  waits; a candidate with no judgement left sends its last one, whose description says it was made before the alerts
  joined.
- **After:** sent again each evaluation while its alerts fire, as findings are; updated when a later judgement
  changes it, more of the rule's alerts join, or one fires again after they had all ended; resolved when they've all
  ended, or when the candidate ends. A judgement made after they ended isn't sent; the finding's page shows what it
  says of them.
- **Instead of the finding's own alert, when an alert is as urgent:** a finding whose judgement saw an alert at least
  as severe as its verdict doesn't send a `DetectiveFinding`: the person has that alert, and its enrichment says
  what's behind it. An alert's severity is its `severity` label read as Detective's own (critical, warning and info,
  or what `notify.alertmanager.severity_labels` maps them to). When every alert on the candidate is less severe than
  the verdict, or has no severity Detective can read, the finding notifies as it would without them, beside the
  enrichment, so a minor alert can't hold back a critical finding. One whose own alert was out before the alert came
  keeps it while its judgements still notify ([Notifications](notifications.md#alertmanager)), and the enrichment
  says so.
- **Every verdict:** an alert with a harmless cause gets its enrichment too, saying so.
- **Limits:** at most [`alerts.enrichment.max_per_day`](configuration.md#alerts) new ones in 24 hours (50 by
  default), updates not counted; one held back goes with a later judgement, if there's room by then. Under
  `notify.shadow`, none is sent, and each is kept on its finding.

Route them beside the alerts, such as to the chat the alerts go to, grouped by what your alerts are grouped by:

```yaml
route:
  routes:
    - receiver: chat
      matchers: ['alertname="DetectiveEnrichment"']
      group_by: [alert, service]
```

A finding's page lists its candidate's alerts, what its judgement says is behind each, and what became of their
enrichments.

## When an alert ends

- **Resolved:** Alertmanager sends it as resolved (`send_resolved`, the default for webhooks).
- **Gone:** an Alertmanager in [`alertmanagers`](configuration.md#alertmanagers) listed it, and none lists it any more,
  five minutes after it was last heard of, so a resolve that was lost doesn't keep it open. Alertmanagers that don't
  answer are left out; when none answers, nothing ends this way. An alert they never listed, such as one from
  Grafana's own alerting or from an Alertmanager Detective doesn't read, doesn't end this way either.
- **Forgotten:** it hasn't been heard of for [`alerts.forget_after`](configuration.md#alerts), 25 hours by default.
  Alertmanager sends a firing alert's group again every `repeat_interval`, 4 hours by default.

Its signal ends then, and its candidate as any other's does.

## Restarts and the store

The alerts are kept in the store, so a restart takes back the ones firing: those still in candidates go on in them;
the others' signals go out again at the first evaluation. Alerts that ended are kept a week. While Detective starts,
the webhook answers 503, and Alertmanager sends the notification again; a notification the store can't keep is
answered 503 too.

## Security

Anyone who can send Detective alerts makes it investigate them with the LLM, at the LLM's cost, and makes findings.
Give Alertmanager `server.alerts_auth`, a credential that can only send alerts: `server.auth`'s works too, but it also
reads findings, gives feedback and changes log levels. Without either, or client certificates, keep the port on a
trusted network ([Security](operations.md#security)).

## Watching it

- **Metrics:** `detective_alerts_received_total` by status and outcome, `detective_alerts_firing`,
  `detective_alerts_signals_total` (`open` or `join_only`), `detective_alerts_ended_total` by why and
  `detective_enrichments_total` by result ([Metrics](metrics.md#alerts)); the signals also count in
  `detective_signals_opened_total{detector="alert"}`, and a finding that held an alert in
  `detective_notify_decisions_total{decision="enriched"}`.
- **The Status page:** the alerts firing, and the enrichments sent over the last day against their cap.
- **Logs:** the `alerts` component: each alert taken at INFO; each received at DEBUG; a WARN when Alertmanager left
  alerts out of a notification for its `max_alerts`. The `notify` component: each enrichment sent, updated or resolved
  at NOTICE; one kept instead under `notify.shadow` (`enrichment kept`), and the end of one kept or held back by the
  cap (`enrichment ended`), at INFO.
