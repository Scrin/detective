# Metrics reference

`detective run` serves its own metrics at `/metrics`, in Prometheus's text format, or OpenMetrics with exemplars
when tracing is on. Scrape them, load [`deploy/prometheus/detective-rules.yaml`](../deploy/prometheus/detective-rules.yaml)
into your rules, and import [`deploy/grafana/detective.json`](../deploy/grafana/detective.json) into Grafana.

Every label has a fixed set of values, listed with it, or values your configuration bounds: signal names, scope
names, entities in your scopes. Besides these, `/metrics` has the Go runtime's `go_*` and the process's `process_*`
metrics.

## State

| Metric | Type | Labels | What it says |
|---|---|---|---|
| `detective_build_info` | gauge | `version`, `revision` | Always 1; which build runs |
| `detective_llm_info` | gauge | `model`, `classify_model`, `prompt` | Always 1; which models judge, and the triage prompt's version. Absent without an `llm` section |
| `detective_shadow` | gauge | — | 1 in shadow mode, when findings notify nobody |
| `detective_ready` | gauge | — | 1 once the first evaluation after a start is done |
| `detective_start_seconds` | gauge | — | How long the last start took, from the process starting to its first evaluation done. Minutes when it read its history whole |
| `detective_start_history` | gauge | `how`: `restored`, `read_whole` | Signals whose history the last start restored from the store, or read whole from the backends. Many `read_whole` after a restart: the saved history didn't fit the configuration any more |
| `detective_healthy` | gauge | — | 1 while `/healthz` answers healthy; 0 once evaluations have stalled |
| `detective_annotations_enabled` | gauge | — | 1 while Grafana annotations are written, 0 after a refused credential turned them off. Absent when annotations aren't configured |
| `detective_reads_failing` | gauge | `part`: a signal's name (a scope's log volume is `log_volume_<scope>`), `logs of scope <scope>`, or `grafana annotations` | 1 for each part whose reads fail, gone when they recover, as the `reads failing` and `reads recovered` log lines say. A failing part's signals see nothing, so they can't fire |

## Evaluation and detection

| Metric | Type | Labels | What it says |
|---|---|---|---|
| `detective_evaluations_total` | counter | `result`: `ok`, `error` (any query failed) | Evaluations, one a minute by default |
| `detective_evaluation_errors_total` | counter | — | Query and read errors during evaluations |
| `detective_last_evaluation_timestamp_seconds` | gauge | — | When the last evaluation finished. Set to the start's time until the first one, so a slow start doesn't look like a stall |
| `detective_evaluated_up_to_timestamp_seconds` | gauge | — | The data time the last evaluation reached: about `detect.lag` behind now when keeping up |
| `detective_last_evaluation_duration_seconds` | gauge | — | How long the last evaluation took |
| `detective_signals_opened_total` | counter | `detector`: `deviation`, `shift`, `saturation`, `health`, `absence`, `restart`, `version`, `reload`, `template`, `signature` | Signals that started |
| `detective_signals_active` | gauge | `detector` | Signals active now |
| `detective_signal_skipped` | gauge | `signal` | 1 for each catalogue signal skipped because its metric has no series |
| `detective_changes_total` | counter | `kind`: `restart`, `version`, `reload`, `annotation` | Changes recorded, which triage sees as possible causes |
| `detective_queries_total` | counter | `backend`: `prometheus`, `loki`; `result`: `ok`, `error` | Requests to the metrics store and Loki, triage's tools included |
| `detective_query_duration_seconds` | histogram | `backend` | How long those requests took, with the trace as exemplar |

## Logs

| Metric | Type | Labels | What it says |
|---|---|---|---|
| `detective_log_lines_read_total` | counter | — | Log lines read from the scopes |
| `detective_log_events_total` | counter | `group`, `workload`: the entities in your scopes; `class`: `error`, `warning`, `info`, `debug`, `unknown` (not classified yet) | Lines read, by entity and class. Its series grow with the entities your scopes cover |
| `detective_log_templates` | gauge | — | Log templates the miner knows |
| `detective_log_templates_unclassified` | gauge | — | Templates waiting for the classifier. Growing for hours: the LLM can't keep up, or fails |

## Candidates and triage

| Metric | Type | Labels | What it says |
|---|---|---|---|
| `detective_candidates_opened_total` | counter | — | Candidates that opened |
| `detective_candidates_merged_total` | counter | — | Candidates folded into an older one when a signal linked them |
| `detective_candidates_open` | gauge | — | Candidates open now |
| `detective_triage_pending` | gauge | — | Candidates waiting for triage |
| `detective_triage_oldest_pending_seconds` | gauge | — | How long the candidate that has waited longest for triage has waited, at the last evaluation; 0 when none waits. Above half an hour: the LLM is down or far too slow |
| `detective_judgements_total` | counter | `kind`: `first` (a candidate's first triage), `again` (judged again after signals joined), `untriaged` (critical, notified without the LLM); `prompt`: the triage prompt's version, `none` without the LLM; `verdict`: `anomaly`, `expected`, `inconclusive`, `untriaged`; `would_notify`: `true`, `false` | Every judgement. `would_notify="true"` per day is the volume shadow mode is judged by; compare prompts with `prompt` |
| `detective_findings_total` | counter | `verdict`; `severity`: `critical`, `warning`, `info` | Findings, counted at their first judgement or untriaged; `detective_judgements_total` counts the ones made again too |
| `detective_rejudgements_total` | counter | `result`: `done`, `failed` (the LLM couldn't be reached in time), `capped` (the limit held one back) | Findings judged again because signals joined their candidate |
| `detective_triage_endings_total` | counter | `ending`: `answered`, `forced_final`, `repaired`, `failed` | How triage conversations ended. `forced_final`: the model used all its tool rounds and was asked for its verdict. A growing share of `forced_final` or `repaired` means the prompt or the tools need work |
| `detective_tool_calls_total` | counter | `tool`: the triage tools, `other` for one that doesn't exist; `outcome`: `ok`, `empty` (no series, lines, traces or alerts), `cut` (cut at the size a result may have), `error`, `refused` (past the calls one answer may make) | Tool calls the model asked for. Many `empty` `query_metrics` calls: the model guesses metric names |
| `detective_verifier_causes_total` | counter | `outcome`: `kept`, `dropped` | Causes the verifier checked |
| `detective_verifier_drops_total` | counter | `reason`: `citation` (cites an item that doesn't exist), `no_evidence`, `quote` (a quote isn't in what it cites), `number` (a number isn't) | Why the verifier dropped causes |
| `detective_verifier_citations_added_total` | counter | `by`: `quote`, `time`, `number` | Citations the verifier added, having found a cause's quote, time or number in an item it didn't cite |
| `detective_verifier_severity_lowered_total` | counter | `reason`: `not_anomaly`, `not_deterministic` (critical without a signal critical on its own), `llm_cap` (above `llm_max_severity`), `untrusted` (all its evidence is text outsiders control) | Severities the verifier lowered |
| `detective_feedback_total` | counter | `feedback`: `useful`, `noise`, `wrong-cause` | Feedback given in the web UI or with `detective feedback` |

## The LLM

| Metric | Type | Labels | What it says |
|---|---|---|---|
| `detective_llm_requests_total` | counter | `purpose`: `triage`, `rejudge`, `classify`; `result`: `ok`, `error` (once retries ran out) | LLM requests |
| `detective_llm_retries_total` | counter | `purpose` | Requests repeated after a 429 or a server error |
| `detective_llm_tokens_total` | counter | `purpose`; `kind`: `prompt`, `completion` | Tokens, for cost |
| `detective_llm_request_duration_seconds` | histogram | `purpose`, `result` | How long LLM requests took, retries and waiting for `requests_per_minute` included, with the trace as exemplar |

## Delivery

| Metric | Type | Labels | What it says |
|---|---|---|---|
| `detective_notify_decisions_total` | counter | `decision`: `notify`, `changed` (an alert already sent changes), `shadow`, `daily_cap`, `not_anomaly`, `low_confidence`, `below_min_severity` | What the notification gate decided for each judgement. `shadow` per day is what turning shadow mode off would send; `daily_cap` means `max_per_day` held one back |
| `detective_notifications_total` | counter | `result`: `ok`, `error` | Sends to Alertmanager |
| `detective_notifications_unsent` | gauge | — | Findings whose notification failed and is tried again each evaluation |
| `detective_annotations_written_total` | counter | — | Grafana annotations created, updated or deleted |
| `detective_annotation_errors_total` | counter | — | Annotation writes that failed |

## The store, the server and Detective's own telemetry

| Metric | Type | Labels | What it says |
|---|---|---|---|
| `detective_store_errors_total` | counter | `op`: `candidate`, `finding`, `cursor`, `templates`, `baselines`, `classifications`, `read` | Store reads and writes that failed. Any is worth a look: findings may not have been kept |
| `detective_auth_refused_total` | counter | `reason`: `no credential`, `wrong credential`, `no client certificate` | Requests to the API, the web UI or `/metrics` refused for their credential. `no credential` is how a browser learns to ask for a password; a stream of `wrong credential` is someone guessing, or a client with an old password |
| `detective_logged_lines_total` | counter | `level`: `TRACE`, `DEBUG`, `INFO`, `NOTICE`, `WARN`, `ERROR`, `CRITICAL`; `component`: the [logging](../README.md#logging) components, `none` for lines without one | Lines Detective logged, counted from its metrics' start. Its log volume, and ERROR and CRITICAL lines to alert on |
| `detective_spans_total` | counter | — | Spans recorded for export, when tracing is on |
| `detective_spans_exported_total` | counter | `result`: `ok`, `error` | Spans sent to the tracing endpoint. What it lacks of `detective_spans_total`, the queue dropped |
