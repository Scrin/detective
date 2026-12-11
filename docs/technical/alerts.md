# Investigating alerts

Your alert rules know what you care about; Detective knows what else is going on. With `alerts.enabled`, Alertmanager
sends Detective the alerts its routes choose, and Detective investigates each as part of what it already watches: an
alert on something Detective has a candidate on joins it, and the candidate is [judged again](triage.md) with the
alert among its signals; an alert on a quiet entity opens a candidate of its own, triaged like any other. Detective
never silences, changes or answers for the alert itself. It's off by default.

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

Without an LLM, alerts still open and join candidates, which the web UI and the API show, untriaged.

## What's taken

- **Every alert of a notification,** firing or resolved, but Detective's own (`DetectiveFinding`,
  `DetectiveEnrichment`), so a route that sends everything to Detective can't loop, and those
  [`alerts.ignore`](configuration.md#alerts) matches, such as `alertname="Watchdog"`.
- **An alert becomes a signal:** detector `alert`, named by its `alertname`, on the entity its labels name, as a
  series' would (the `alerts` source of [`entities.sources`](configuration.md#entities), by default the metrics
  source's labels, then the log source's the metrics source lacks). An alert whose labels name no entity, such as one
  whose rule sums them away, is its `alertname`'s: it opens a candidate of its own, or joins one of the same alert.
  The signal's summary is the alert's `summary` or `description` annotation.
- **When:** an evaluation runs [`detect.lag`](configuration.md#detect) behind the clock, so an alert's signal goes out
  at the first evaluation that reaches its start: about a minute after Alertmanager sends it, besides its
  `group_wait`.
- **At most [`alerts.max_per_day`](configuration.md#alerts) a day** (20 by default, over the last 24 hours) open
  candidates of their own. Beyond it, an alert's signal only joins the candidates open on its entity, so an alert storm
  can't run up the LLM's bill.
- **What triage sees:** the alert's labels and annotations, in the evidence pack's alerts and among the candidate's
  signals, redacted as everything sent to the LLM is ([Redaction](redaction.md)).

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
  `detective_alerts_signals_total` (`open` or `join_only`) and `detective_alerts_ended_total` by why
  ([Metrics](metrics.md#alerts)); the signals also count in `detective_signals_opened_total{detector="alert"}`.
- **Logs:** the `alerts` component: each alert taken at INFO; each received at DEBUG; a WARN when Alertmanager left
  alerts out of a notification for its `max_alerts`.
