# Observability: watching Detective itself

Detective exports Prometheus metrics, logs structured lines and can trace its own work, so it can be watched with the
same stack it watches.

## Metrics, alert rules and the dashboard

Scrape `/metrics` and load [`deploy/prometheus/detective-rules.yaml`](../../deploy/prometheus/detective-rules.yaml).
Its rules, by job and instance:

| Rule | Severity | Fires when |
|---|---|---|
| `DetectiveStalled` | warning | No evaluation has finished for 10 minutes, or none since a start half an hour ago |
| `DetectiveQueriesFailing` | warning | More than 10 evaluations in 30 minutes had a query fail |
| `DetectiveLogsBehind` | warning | A scope's log reads are more than 15 minutes behind |
| `DetectiveClassificationBehind` | info | A new log template has waited more than an hour for the classifier |
| `DetectiveLLMFailing` | warning | More than 5 LLM requests failed in an hour, and none succeeded |
| `DetectiveLLMSpendLimit` | warning | The provider said its spending limit or credit is spent |
| `DetectiveTriageBehind` | warning | A candidate has waited more than half an hour past its time for triage |
| `DetectiveStoreFailing` | warning | A store read or write failed in the last 30 minutes |
| `DetectiveNotificationsFailing` | warning | A notification has been unsent for 30 minutes |
| `DetectiveAnnotationsOff` | warning | Grafana refused the annotations credential, so annotations are off |
| `DetectiveMemoryNearlyFull` | warning | The heap left after a collection is over 80% of the memory limit |
| `DetectiveErrorsLogged` | warning | Detective logged an ERROR or CRITICAL line |
| `DetectiveAuthGuessing` | warning | Wrong credentials keep coming, more than one every 5 seconds |
| `DetectiveUnknownHost` | warning | A request came for a name that isn't Detective's own, without `server.auth` |
| `DetectiveDailyCapHit` | info | A finding was held back at `notify.alertmanager.max_per_day` in the last day |
| `DetectiveMetricMLPushSilent` | warning | With `metricml`, no pushed sample was taken for 10 minutes |
| `DetectiveMetricMLSlow` | warning | With `metricml`, the models took more than 30 seconds an evaluation |
| `DetectiveMetricMLBackfillFailing` | warning | With `metricml`, reads of new series' history fail and none succeed |
| `DetectiveMetricMLCapHit` | info | With `metricml`, a signal was held back at `metricml.max_candidates_per_day` in the last day |

Most wait a few minutes (`for`) before firing. Detective being down altogether is for your usual `up == 0` rule on
its scrape target.

The [metrics reference](metrics.md) describes every metric: its labels, their values and what a change in it means.
[`deploy/grafana/detective.json`](../../deploy/grafana/detective.json) is a dashboard of the same metrics: the funnel
from signals to notifications, what's detected, correlated and triaged, inside triage (tool calls, endings, the
verifier, evidence), LLM use and cost, the logs read per scope, delivery, the learned models with their push and
backfill, and Detective's own health. It needs only the metrics store.

The web UI's Status page leads with what's wrong now, each with what to do and which metric to graph
([Web UI](web-ui.md#the-pages)).

## Logging

`run` and `serve` log JSON lines to stdout (or text, with `log.format: text`); the other commands log text to stderr,
at WARN unless `-log-level` says otherwise. Each line has a `level`, a short, stable `msg` naming the event, and the
`component` that logged it, with the details in attributes.

| Level | What gets logged | Lines on a small stack¹ |
|---|---|---|
| TRACE | Every step: each query, each series' evaluation, the LLM's requests and answers (redacted, as sent), the raw lines behind signature matches | about 140,000 an hour from detection alone |
| DEBUG | Each unit of work: every evaluation, each scope's log read, near misses a detector held back, LLM requests and tool calls, annotation writes, API requests | about 350 an hour, plus one per API request while the web UI is open |
| INFO | What a person wants to know: signals and candidates opening and closing, findings, the configuration at start, an hourly summary | 150–250 a day, NOTICE included |
| NOTICE | The significant normal events: starts and stops, findings that notify or would, notifications sent or held back, reads that recover after failing, feedback and log level changes (with `via`: the web UI or the API) | a few a day |
| WARN | A failure Detective carries on from or retries: reads that start failing (a signal's query, a scope's logs, Grafana's annotations; once until they recover), a triage attempt, a notification, an annotation write, a store write; and what's worth a look: a credential sent over plain HTTP (at start), wrong credentials given to the API or web UI (at most once a minute) | |
| ERROR | A function stopped working: triage given up for a candidate, annotations turned off by a refused credential | |
| CRITICAL | Detective can't start, or stops because of a failure | |

¹ 31 signals, four log scopes and about 600,000 log lines an hour, measured with `backtest` and `run`.

```yaml
log:
  level: info              # trace, debug, info, notice, warn, error or critical
  components: { llm: debug } # a level for single components
  summary_every: 1h        # 0 turns the summary off
```

The components are `runner`, `detect`, `intake`, `correlate`, `triage`, `classify`, `llm`, `query`, `notify`,
`annotate`, `server`, `store`, `tracing`, `metricml` and `alerts`. `-log-level` overrides `log.level`.

Levels can change while Detective runs, without a restart: on the web UI's Status page, or with `PUT /api/log`, which
needs the same auth as the rest of `/api`. A change reverts to the configured levels by itself, after an hour unless
the request says otherwise and after a day at most, so a forgotten TRACE can't fill the disk:

```sh
curl -X PUT -H 'Content-Type: application/json' -d '{"level": "info", "components": {"llm": "debug"}, "for": "30m"}' http://localhost:8080/api/log
curl -X DELETE http://localhost:8080/api/log    # back to the configured levels now
```

Secrets are never logged. Neither are feedback notes, which can name people: a feedback line says whether there was
one. Raw log lines and the LLM's text appear only at TRACE. Durations are Go duration strings (`"1.5s"`), which
LogQL's `unwrap duration(…)` reads. Grafana colours NOTICE like INFO.

```logql
{container="detective"} | json | level=~"NOTICE|WARN|ERROR|CRITICAL"   # what needs a look
{container="detective"} | json | msg="summary"                         # the hourly summaries
```

## Tracing

Detective can record its own work as OpenTelemetry traces and send them over
[OTLP/HTTP](https://opentelemetry.io/docs/specs/otlp/) (protobuf) to Tempo, an OpenTelemetry Collector or anything
else that takes OTLP. It's off by default.

```yaml
tracing:
  endpoint: https://otlp.example.com   # /v1/traces is appended
  http_config:                         # as for every connection: Basic auth, mTLS, headers, proxies
    basic_auth: { username: detective, password_file: /run/secrets/otlp_password }
  resource_attributes:                 # service.name, service.version and service.instance.id are set for you
    host.name: host1.example.com
    deployment.environment.name: production
  # sampling: 1               # share of the traces Detective starts itself; a caller's decision is followed
  # evaluation_sampling: 1    # share of the every-minute evaluation traces, the bulk of the spans
  # propagate: true           # send W3C trace context with every request Detective makes
  # capture_llm_content: true # the LLM's messages on spans, redacted as sent, and its replies; off by default
```

Without a `tracing` section, the
[standard variables](https://opentelemetry.io/docs/languages/sdk-configuration/otlp-exporter/) work instead:
`OTEL_EXPORTER_OTLP_ENDPOINT` (or `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`), `OTEL_EXPORTER_OTLP_HEADERS`,
`OTEL_EXPORTER_OTLP_CERTIFICATE` and the client certificate and key, `OTEL_SERVICE_NAME`, `OTEL_RESOURCE_ATTRIBUTES`,
`OTEL_TRACES_SAMPLER` and its argument, `OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT=true` for the LLM's
messages, and `OTEL_SDK_DISABLED`. The section wins when both are there. Only the `http/protobuf` protocol is supported:
Detective carries no gRPC. `detective check` tests the endpoint with an empty export.

### What's traced

| Trace | What's in it |
|---|---|
| `evaluate`, every minute | A `detect <signal>` span per signal with its queries under it, signals opened, closed and held back as events; `read logs <scope>` per scope; `correlate`; the annotation writes and notifications |
| `invoke_agent triage`, per candidate | `build evidence`, a `chat <model>` span per LLM request, `execute_tool <name>` per tool call with its queries, and `verify`; it ends with the verdict. Linked to the evaluation that found the candidate |
| `classify templates` | The batch of log templates and the `chat` span that classified them |
| `start` | Opening the store, pruning signals, reading log history, resuming candidates left open |
| HTTP requests | A SERVER span per API and web UI request, named by route; `/healthz` and `/metrics` aren't traced. One whose client left before the answer has status 499 and is no error |
| CLI commands | `backtest`, `investigate`, `check`, `discover`, `probe` and `metricml replay` each make one trace of the whole run |

LLM spans follow OpenTelemetry's [GenAI conventions](https://opentelemetry.io/docs/specs/semconv/gen-ai/):
`gen_ai.request.model`, token usage, finish reasons and, with `capture_llm_content`, `gen_ai.system_instructions`,
`gen_ai.input.messages` and `gen_ai.output.messages`. The messages are what the provider gets, redacted, but in your
tracing backend anyone who can read traces can read them, evidence and all, so they're off unless you turn them on.
Tempo cuts attributes over 2 KB by default. `llm.provider_name` names the provider (`gen_ai.provider.name`), by
default `base_url`'s host. Retries and waits for the request limit are span events.

### Joining the rest of the stack

Every request Detective makes carries [W3C](https://www.w3.org/TR/trace-context/) `traceparent`, so a backend that
traces, such as Mimir or a reverse proxy in front of it, puts its spans under Detective's: one evaluation's trace shows
each query down to the storage it read. Requests to Detective that carry `traceparent`, such as from a tracing reverse
proxy, continue the caller's trace and follow its sampling decision. `propagate: false` keeps the backends' traces
separate.

Bulk reads are the exception: the baselines' history at start, counting each signal's series, the log history read
at start, and everything `backtest` reads. Their backends' spans would make one trace of tens of megabytes, more than
a tracing backend keeps (Tempo drops a trace's spans past 5 MB by default, and Detective's own arrive last), so those
requests carry no trace context and the backends trace them separately.

### Linking

- Log lines written inside a sampled trace carry `trace_id` and `span_id`. A Loki
  [derived field](https://grafana.com/docs/grafana/latest/datasources/loki/configure/) on `"trace_id":"(\w+)"` turns
  them into links.
- A finding records its triage's trace: in the API and web UI, and as the `trace_id` annotation of its alert.
- `detective_query_duration_seconds` and `detective_llm_request_duration_seconds` carry the trace as an exemplar.
  While tracing is on, `/metrics` serves the OpenMetrics format, which exemplars need; the scraper must keep them,
  such as Prometheus with
  [`--enable-feature=exemplar-storage`](https://prometheus.io/docs/prometheus/latest/feature_flags/#exemplars-storage)
  and `send_exemplars: true` on remote write.

### Volume and limits

On a stack of about 30 signals, an evaluation is about 100 to 150 of Detective's own spans, and the backends' spans
join it: with Mimir tracing its queries, an evaluation's trace is about 1,200 spans and 1 MB. A triage is about 20
spans. LLM messages add a few megabytes a day at 25 triages and 100 classification batches. `evaluation_sampling` and
`propagate` are the knobs, and `detective_spans_total` and `detective_spans_exported_total{result}` count what's
recorded and sent. Export never holds up detection: spans queue, are sent in batches, and are dropped when the
endpoint stays down, with a WARN at most once a minute.

Tempo cuts any attribute longer than 2 KB by default (`distributor.max_attribute_bytes`), which cuts LLM messages
short: a triage request is typically 10 to 50 KB. Raise it, for example to `131072`, to keep them whole. A proxy in
front of the endpoint may limit the request body; Detective's batches are gzip-compressed and usually well under a
megabyte.

```traceql
{ resource.service.name = "detective" && name = "evaluate" && duration > 30s }    # slow evaluations
{ resource.service.name = "detective" && span.detective.candidate = "<id>" }     # one candidate's triage
{ resource.service.name = "detective" && span.gen_ai.operation.name = "chat" && status = error }
```
