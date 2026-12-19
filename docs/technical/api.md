# API reference

Detective's HTTP API is what its web UI reads, and scripts can use it too. Until 1.0, a minor release may change it;
its release notes say how.

## Basics

- **Where:** the paths below, on `server.listen` (`:8080` by default), over HTTPS with `server.tls`.
- **Authentication:** the same as the web UI's: `server.auth` (Basic or Bearer) and client certificates, on every path
  but `/healthz`, and on `/metrics` unless `server.metrics_auth` is `false`
  ([authentication](web-ui.md#authentication)). Without `server.auth`, requests must be addressed to one of
  Detective's own names (`server.allowed_hosts`).
- **Responses** are JSON, but for `/healthz`, `/metrics` and the stream. Times are RFC 3339; durations in parameters
  are Go durations, such as `24h` or `30m`.
- **IDs:** a finding or candidate is named by its full ID or its short one, as alerts and the web UI show it.
- **Errors** are plain text saying what was wrong and what to send instead, with a status:

| Status | When |
|---|---|
| `400` | A parameter or body it can't take, such as `since=yesterday` |
| `401` | No credential, or a wrong one |
| `403` | A host name that isn't Detective's, without `server.auth`; a feedback or log level change from another site |
| `404` | No such finding, candidate or path; `/api/v1/write` with the learned models off |
| `413` | A body over its limit |
| `415` | A body that isn't JSON, or a push that isn't `remote_write` 1.0 |
| `501` | An endpoint of the learned models while they're off |
| `503` | Busy or not ready yet, such as while Detective starts; send it again later |

The examples linked below are real responses, from the API's tests over synthetic data
([`internal/webapi/testdata`](../../internal/webapi/testdata/)). The web UI's types,
[`web/src/api/types.ts`](../../web/src/api/types.ts), describe every field.

## Health and metrics

| Endpoint | What it returns |
|---|---|
| `GET /healthz` | `ok` and 200 while Detective is healthy; 503 and why when evaluations have stalled. Always open, for health checks |
| `GET /metrics` | Detective's own metrics, in Prometheus's format ([reference](metrics.md)); OpenMetrics while tracing is on |

## Findings and candidates

| Endpoint | Parameters | What it returns |
|---|---|---|
| `GET /api/findings` | `since`, a duration, `168h` by default; `limit`, the most a page holds; `after`, the cursor of the next page | Findings, newest first: their verdict, severity, entity, signals, judgements and feedback ([example](../../internal/webapi/testdata/findings.json)). When there are more, a `Link` header with `rel="next"` gives the next page's address |
| `GET /api/findings/{id}` | | One finding in full: the finding, its candidate, the evidence and transcript (`case`), its earlier judgements, past findings of the same problem, and links into Grafana ([example](../../internal/webapi/testdata/finding.json)); with [`alerts`](alerts.md), the finding's `enrichments`: what was sent beside each alert rule on its candidate ([example](../../internal/webapi/testdata/finding-alert.json)) |
| `POST /api/findings/{id}/feedback` | A JSON body: `{"feedback": "useful", "note": "…"}`, the feedback `useful`, `noise` or `wrong-cause` | 204. Refused from another site's page. `noise` on a finding that notified resolves its alert at `detective run`'s next evaluation ([feedback](notifications.md#feedback)) |
| `GET /api/candidates` | `since`, as above | Candidates, with or without a finding: their signals, entity and triage state ([example](../../internal/webapi/testdata/candidates.json)) |
| `GET /api/candidates/{id}` | | One candidate in full, with its finding if it has one ([example](../../internal/webapi/testdata/candidate.json)) |

## The overview, rules and settings

| Endpoint | Parameters | What it returns |
|---|---|---|
| `GET /api/overview` | `from`, a date such as `2026-11-01` in the configured time zone; or `since`, a duration; or neither, for all time. `prompt`, a triage prompt's version, to narrow to it | The overview page's numbers: totals, a day at a time, feedback, noise, how each prompt did, and what the LLM cost, with this month's spend so far and its projection ([example](../../internal/webapi/testdata/overview.json)) |
| `GET /api/rules` | | The suppression rules with what each held back, and the rules noise feedback suggests ([example](../../internal/webapi/testdata/rules.json)) |
| `GET /api/settings` | | What the web UI needs to know of the configuration: the version, time zone, whether there's triage, shadow mode and what notifies ([example](../../internal/webapi/testdata/settings.json)) |
| `GET /api/status` | | What Detective is doing: its phase, the last evaluation, signals active and skipped, open candidates, the LLM's requests, tokens and cost by purpose, the findings' alerts firing (short IDs, severities and since when, no titles), and the problems the Status page leads with |
| `GET /api/store` | | What the store holds: the database's version and size, each table's size and rows, and what each signal took part in lately ([example](../../internal/webapi/testdata/store.json)) |

## Log levels

| Endpoint | What it does |
|---|---|
| `GET /api/log` | The configured levels, those in effect, when a change reverts, and the names it takes ([example](../../internal/webapi/testdata/log.json)) |
| `PUT /api/log` | Changes the levels for a while: `{"level": "info", "components": {"llm": "debug"}, "for": "30m"}`; an hour unless `for` says otherwise, a day at most. Refused from another site's page |
| `DELETE /api/log` | Back to the configured levels now |

[Logging](observability.md#logging) says what each level logs.

## Alerts

| Endpoint | Body | What it does |
|---|---|---|
| `POST /api/alertmanager` | An Alertmanager webhook notification, JSON, as a `webhook_config` sends it, or Grafana alerting's webhook contact point | Takes its alerts for [investigation](alerts.md): `server.alerts_auth`'s credential, which nothing else takes, or `server.auth`'s. 204 when taken. 400 for a body that isn't a notification, 413 over 8 MB (set `max_alerts` in the `webhook_config`), 415 for another type than JSON, 404 with `alerts.enabled` off, 503 while starting or when the store can't keep them: Alertmanager sends again on a 5xx, not on a 4xx |

## The learned models (experimental)

Each answers 501 while `metricml.enabled` is off. `group` and `only` choose a display, as the web UI's address keeps
them: `group`, a label to group the wall by (`job` by default, `-` for none), and `only`, once for each group shown,
up to 1,000.

| Endpoint | Parameters | What it returns |
|---|---|---|
| `GET /api/metricml` | | The Metric ML page's numbers ([example](../../internal/webapi/testdata/metricml-overview.json)) |
| `GET /api/metricml/series` | `key`, a series' key | One series: its values against its usual range, its anomalous spans and its models ([example](../../internal/webapi/testdata/metricml-series.json)) |
| `GET /api/metricml/wall` | `layout`, the layout version the caller has; `group`, `only` | The LED wall's frame, and its layout when it changed since `layout` ([example](../../internal/webapi/testdata/metricml-wall.json)) |
| `GET /api/metricml/pixel` | `layout`, `pixel`; `group`, `only` | The series behind one pixel, for the hover card ([example](../../internal/webapi/testdata/metricml-pixel.json)) |
| `GET /api/metricml/jury` | `key`, or `layout` and `pixel`, to pin a series; `group`, `only` | The jury on the pinned series, or on the autopilot's pick ([example](../../internal/webapi/testdata/metricml-jury.json)) |
| `GET /api/metricml/stream` | `layout`; `pin_key`, `pin_layout` and `pixel` to pin; `group`, `only` | Server-Sent Events as the models change: `wall` (a whole frame), `pixels` (the ones that changed), `jury`, `nojury` and `ping` (at least every 15 seconds). At most 32 streams at once; more get 503 |
| `POST /api/v1/write` | Prometheus's `remote_write` 1.0: snappy-compressed protobuf | Takes `server.push_auth`'s credential, which nothing else does, or `server.auth`'s. 204 when taken. 400 for a body it can't decode, 413 over the limits, 415 for another protocol, 503 while busy or starting, 404 with the models off. The [learned models' push section](learned-models.md#push) has the limits |
