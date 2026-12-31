# Metrics reference

`detective run` serves its own metrics at `/metrics`, in Prometheus's text format, or OpenMetrics with exemplars
when tracing is on. Scrape them, load [`deploy/prometheus/detective-rules.yaml`](../../deploy/prometheus/detective-rules.yaml)
into your rules, and import [`deploy/grafana/detective.json`](../../deploy/grafana/detective.json) into Grafana.

Every label has a fixed set of values, listed with it, or values your configuration bounds: signal names, scope
names, entities in your scopes. A counter's series are there at 0 from the start for every value Detective knows
then, so `increase()` and `rate()` count its first event after a restart, which a series made at that event, at 1,
wouldn't show; only those found as it runs, such as the entities in `detective_log_events_total` and the routes and
codes of `detective_http_requests_total`, appear with their first event. Besides these, `/metrics` has the Go runtime's `go_*` and the process's `process_*`
metrics, `go_gc_heap_live_bytes` among them: the heap left after the last collection, which `DetectiveMemoryNearlyFull`
compares with `detective_memory_limit_bytes`.

## State

| Metric | Type | Labels | What it says |
|---|---|---|---|
| `detective_build_info` | gauge | `version`, `revision` | Always 1; which build runs |
| `detective_llm_info` | gauge | `model`, `classify_model`, `prompt` | Always 1; which models judge, and the triage prompt's version. Absent without an `llm` section |
| `detective_shadow` | gauge | — | 1 in shadow mode, when findings notify nobody |
| `detective_ready` | gauge | — | 1 once the first evaluation after a start is done |
| `detective_memory_limit_bytes` | gauge | `source`: `GOMEMLIMIT`, `container`, `machine`, `none` | Go's soft memory limit, which Detective sets at start: `GOMEMLIMIT` when it's set, otherwise 90% of the container's memory limit, otherwise 90% of the machine's memory; 0 with `none`. The heap left after a collection (`go_gc_heap_live_bytes`) past 80% of it is the Status page's memory problem and `DetectiveMemoryNearlyFull`: take fewer series or give Detective more memory |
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
| `detective_signals_opened_total` | counter | `detector`: `deviation`, `shift`, `saturation`, `health`, `absence`, `restart`, `version`, `reload`, `template`, `signature`, `metricml`, `alert`, `trace` | Signals that started. A `metricml` or `trace` signal that gets to open a candidate of its own counts again, as does a `trace` signal in no candidate at a restart |
| `detective_signals_closed_total` | counter | `detector` | Signals that ended. Against `detective_signals_opened_total`: which detectors churn |
| `detective_trace_patterns` | gauge | | Error patterns in traces the trace detector knows: seen on their service in the last `detect.traces.known_days`. Growing day after day: services fail in ever new ways, or a mask is missing and IDs split patterns |
| `detective_trace_patterns_new_total` | counter | `outcome`: `signal` (it raised a trace signal), `learned` (first seen while the detector warmed up, or on an ignored service) | Error patterns first seen on their service. `signal` a day is the trace signals' rate; many at once after a deploy are the deploy's new failures |
| `detective_trace_errors_lasting_total` | counter | `outcome`: `open` (its signal may open a candidate of its own), `same_service` (it may too, but goes to the candidate another of its service has open), `capped` (past `detect.traces.open.max_per_day`, so it only joins), `off` (`detect.traces.open.enabled` is false, so it only joins) | New error patterns that [lasted](detection.md#traces). `off` is the most turning the rule on would open: it counts every pattern of an outage, which would make one candidate. `capped` above 0: a day with several failing services, or a cap that's too low |
| `detective_signals_active` | gauge | `detector` | Signals active now |
| `detective_signals_held_back_total` | counter | `detector`: `deviation`, `shift`, `saturation`; `reason`: `settled` (deviation: the series settled at a new level), `lasting` (deviation: the value continues a level the series has kept since its last deviation began, which was reported then), `too_small` (below `min_delta` or `min_relative`), `usual_pattern` (shift: within the usual daily pattern), `inconsistent` (shift: the last half hour wasn't consistently past the old level), `levelled_off` (saturation: the line reaches the limit in time, but the value has stopped rising) | Near misses: series past a detector's threshold whose condition didn't hold, counted once as each begins. Many `too_small` on a signal you care about: its `min_delta` may be too high |
| `detective_signal_series` | gauge | `signal` | Series each signal watched at the last evaluation, counting those seen within the baseline window: what Detective actually watches. A health signal whose query keeps only bad values, such as `rate(...) > 0`, is at 0 while all is well; another signal at 0 sees nothing |
| `detective_signal_evaluation_seconds` | gauge | `signal` | How long each signal took at the last evaluation, its queries included: which one makes evaluations slow |
| `detective_series_events_total` | counter | `event`: `appeared` (new to a signal after the start), `gone` (no data for the baseline window), `rearmed` (deviation watches a settled series again), `settled` (a lasting deviation taken as the series' new level), `grown` (a settled series went twice as far past its usual range as its deviation had on average, such as a leak, and is reported again) | Churn in what's watched. A burst of `appeared` and `gone` together: a relabelling or a scrape change renamed series |
| `detective_signal_skipped` | gauge | `signal` | 1 for each signal skipped because its metric has no series, or the check for it failed; gone once a check finds it |
| `detective_changes_total` | counter | `kind`: `restart`, `version`, `reload`, `annotation` | Changes recorded, which triage sees as possible causes |
| `detective_queries_total` | counter | `backend`: `prometheus`, `loki`, `tempo` (with the trace detector); `result`: `ok`, `error` | Requests to the metrics store, Loki and Tempo, triage's tools included |
| `detective_query_duration_seconds` | histogram | `backend` | How long those requests took, with the trace as exemplar |

## Logs

| Metric | Type | Labels | What it says |
|---|---|---|---|
| `detective_log_lines_read_total` | counter | `scope` | Log lines read, by scope: which scope's volume drives the cost |
| `detective_log_reads_total` | counter | `scope`; `result`: `ok`, `error` | Reads of a scope's lines, one or more an evaluation |
| `detective_log_read_lag_seconds` | gauge | `scope` | How far behind now the end of the scope's last good read is, at the last evaluation: about `detect.lag` and an evaluation when keeping up. Growing: reads fail, and the scope's log signals are late or missing |
| `detective_log_reads_truncated_total` | counter | `scope` | Reads cut at the line limit: lines in that stretch weren't seen. Steady: the scope reads too much in one go; narrow its selector |
| `detective_loki_requests_halved_total` | counter | `what`: `chunk` (a metric query's time range), `page` (the lines a read asks for) | Loki requests made smaller because the answer was too big. Steady: Loki's limits are tight for Detective's queries |
| `detective_log_templates_created_total` | counter | `scope` | Templates new to an entity group, after the start. A burst: a new version, or a new failure |
| `detective_log_events_total` | counter | `group`, `workload`: the entities in your scopes; `class`: `error`, `warning`, `info`, `debug`, `unknown` (not classified yet) | Lines read, by entity and class. Its series grow with the entities your scopes cover |
| `detective_log_templates` | gauge | — | Log templates the miner knows |
| `detective_log_templates_unclassified` | gauge | — | Templates waiting for the classifier. Growing for hours: the LLM can't keep up, or fails |
| `detective_unclassified_oldest_seconds` | gauge | — | How long the template that has waited longest for the classifier has waited, counted from the start's first evaluation at the earliest; 0 when none waits |
| `detective_templates_classified_total` | counter | `class`: `error`, `warning`, `info`, `debug`, `unanswered` (the answer left it out, so it's asked again) | What the classifier decided |
| `detective_templates_fell_back_total` | counter | — | New templates decided by keywords because the classifier hadn't answered within its wait. Many: the classifier is slow or failing, and new-error signals are rougher |
| `detective_signature_matches_total` | counter | `signature`: `disk_full`, `io_error`, `filesystem_error`, `oom_kill`, `segfault`, `tls_expired`, `log_suppression`, `too_many_open_files`, `hung_task`, `kernel_panic` | Lines the known failure signatures matched, warnings and errors only |

## Candidates and triage

| Metric | Type | Labels | What it says |
|---|---|---|---|
| `detective_candidates_opened_total` | counter | `recurring`: `true` (earlier ones happened at the same time of day), `false` | Candidates that opened |
| `detective_signal_links_total` | counter | `reason`: `same_workload`, `after_restart` (the same signal, after a restart), `host_wide` (a host-wide signal on the same scope), `related_entity` (closely related, within the join window), `host_level` (related only by their host, such as node-exporter's signals and a container's, within 10 minutes), `wave` (the same signal starting together on the same scope or group), `alert` (an [alert](alerts.md) and a signal on exactly the same entity, however far apart they started) | Signals that joined an open candidate, and why. Against `detective_candidates_opened_total`: how much correlation groups |
| `detective_signal_links_refused_total` | counter | `reason`: `join_only` (the member only joined, as evidence, such as a learned model's signal: nothing joins through it but its own later occurrence), `no_scope` (the member has no scope, such as a trace service without a host, which names its workload on every host, and the signal's scope is new to the candidate; or a signal without a scope would have merged candidates on other scopes), `sealed` (the candidate is sealed, as its finding had all its judgements, and the signal isn't one of its own), `notified` (the candidate's finding notified, as did that of the candidate the signal joined: the two stay apart, each with its alert) | Links to an open candidate that didn't count, so the signal opened a candidate of its own or joined another. A rise in `join_only` follows the learned models' join tier; `no_scope` counts the trace services shared by several hosts; `sealed`, what long-lived candidates would have taken in unjudged |
| `detective_candidate_signals` | histogram | — | Signals in each candidate when it ended: whether changes such as deploys make giant candidates |
| `detective_candidates_resumed_total` | counter | — | Candidates an earlier run left open, carried over a restart |
| `detective_candidates_merged_total` | counter | — | Candidates folded into another when a signal linked them: into the oldest, or into the one whose finding notified |
| `detective_candidates_sealed_total` | counter | — | Candidates sealed as their findings had all the judgements they get: from then on only their own signals join them, and anything else that links to them opens a candidate of its own. Each is a problem that lasted through four judgements |
| `detective_candidates_open` | gauge | — | Candidates open now |
| `detective_triage_pending` | gauge | — | Candidates waiting for triage |
| `detective_triage_oldest_pending_seconds` | gauge | — | How long the candidate that has waited longest for triage has waited past the time its triage was meant to start, at the last evaluation; 0 when none waits. The planned waits don't count: for a new candidate's signals to settle, and up to half an hour between a finding's judgements. Retries after failures do. Above half an hour: the LLM is down or far too slow |
| `detective_triage_wait_seconds` | histogram | `kind`: `first`, `again`, `recheck` (an alert firing `rejudge_after` since the last judgement) | From a candidate opening, or growing for a judgement again, to its first triage starting. Settling takes 3 to 15 minutes, and judgements again are spaced half an hour apart; more is the LLM's queue |
| `detective_triage_seconds` | histogram | `kind` | How long one triage took, evidence, LLM requests and tools included, with the triage's trace as exemplar |
| `detective_evidence_items_total` | counter | `kind`: `signal`, `series`, `learned` (a learned model's signal's series against their usual range), `context`, `fields`, `breakdown`, `trace` (a trace signal's example trace), `self`, `changes`, `restarts` (hosts that booted together), `alerts`, `neighbours`, `recurrence`, `past`, `again`, `note` | Items in the evidence packs triage starts from |
| `detective_evidence_missing_total` | counter | `item`: `series`, `context`, `fields`, `breakdown`, `trace`, `restarts`, `alerts`, `silences`, `past` | Evidence the pack builder wanted and couldn't read: triage judged with less. Steady: a backend fails Detective's evidence queries, or, for `trace`, Tempo keeps traces for less than candidates wait to be judged |
| `detective_evidence_pack_bytes` | histogram | — | Each evidence pack's size before tool calls add to it: the main part of a triage's prompt tokens |
| `detective_redact_known_values` | gauge | `label`: the labels in your `mask_labels` | Values of each masked label learnt, from the learned models' series as they come and from the metrics store and Loki every hour, which are masked wherever they're written, not only beside their label's name; single plain words and values under three characters aren't counted, as they're masked beside their label's name only. 0 for a label in use: its values aren't in the series Detective reads, so only the forms beside its name are masked |
| `detective_redactions_total` | counter | `mask`: `secret`, `ip`, `email`, `url`, the names in your `mask_patterns` and the labels in your `mask_labels` | Values masked before text went to the LLM, each time it went. A rise in `secret`: secrets in logs, worth fixing at their source |
| `detective_judgements_total` | counter | `kind`: `first` (a candidate's first triage), `again` (judged again after signals joined), `recheck` (judged again as its alert had fired `rejudge_after` since the last judgement), `untriaged` (critical, notified without the LLM); `prompt`: the triage prompt's version, `none` without the LLM; `verdict`: `anomaly`, `expected`, `inconclusive`, `untriaged`; `would_notify`: `true`, `false` | Every judgement. `would_notify="true"` per day is the volume shadow mode is judged by; compare prompts with `prompt` |
| `detective_findings_total` | counter | `verdict`; `severity`: `critical`, `warning`, `info` | Findings, counted at their first judgement or untriaged; `detective_judgements_total` counts the ones made again too |
| `detective_rejudgement_changes_total` | counter | `from`, `to`: `notify`, `quiet` | Judgements again that switched whether the finding notifies |
| `detective_rejudgements_total` | counter | `result`: `done`, `failed` (the LLM couldn't be reached in time), `capped` (the limit held one back: signals that joined before the candidate was sealed) | Findings judged again because signals joined their candidate |
| `detective_triage_endings_total` | counter | `ending`: `answered`, `asked`, `forced_final`, `repaired`, `failed` | How triage conversations ended. `answered`: the model's own last answer was the verdict; `asked`: it stopped calling tools with an answer that wasn't the verdict, which was then asked for, a request more; `forced_final`: it was still calling tools when its rounds ran out, and was asked for its verdict. A growing share of `asked`, `forced_final` or `repaired` means the prompt or the tools need work |
| `detective_tool_calls_total` | counter | `tool`: the triage tools, `other` for one that doesn't exist; `outcome`: `ok`, `empty` (no series, lines, traces or alerts), `cut` (cut at the size a result may have), `error` (it failed, or its arguments were wrong, such as a log query for `query_metrics`), `refused` (past the calls one answer may make) | Tool calls the model asked for. Many `empty` `query_metrics` calls: the model guesses metric names |
| `detective_verifier_causes_total` | counter | `outcome`: `kept`, `dropped` | Causes the verifier checked |
| `detective_verifier_drops_total` | counter | `reason`: `citation` (cites an item that doesn't exist), `no_evidence`, `quote` (a quote isn't in what it cites), `number` (a number isn't) | Why the verifier dropped causes |
| `detective_verifier_citations_added_total` | counter | `by`: `quote`, `time`, `number` | Citations the verifier added, having found a cause's quote, time or number in an item it didn't cite |
| `detective_verifier_severity_lowered_total` | counter | `reason`: `not_anomaly`, `not_deterministic` (critical without a signal critical on its own), `llm_cap` (above `llm_max_severity`), `untrusted` (all its evidence is text outsiders control) | Severities the verifier lowered |
| `detective_verifier_severity_raised_total` | counter | `reason`: `fault` (an anomaly below `warning` with a signature hit that's a failure in itself, such as the OOM killer ending a process) | Severities the verifier raised. A steady share of the anomalies means the model rates such failures lower than the floor: worth reading which, and the feedback they get |
| `detective_verifier_alert_notes_total` | counter | `outcome`: `kept`, `joined` (to an earlier one on the same alert rule), `dropped` (on an alert the candidate doesn't hold) | Notes on alerts the verifier checked: what triage says is behind each alert, sent beside it. Dropped ones rising means the model misnames the alerts; joined ones, that it writes a note for each of a rule's alerts, though it's asked for one |
| `detective_feedback_total` | counter | `feedback`: `useful`, `noise`, `wrong-cause` | Feedback given in the web UI or with `detective feedback` |

## The LLM

| Metric | Type | Labels | What it says |
|---|---|---|---|
| `detective_llm_requests_total` | counter | `purpose`: `triage`, `rejudge`, `classify`; `result`: `ok`, `error` (once retries ran out) | LLM requests |
| `detective_llm_retries_total` | counter | `purpose` | Requests repeated after a 429 or a server error |
| `detective_llm_tokens_total` | counter | `purpose`; `kind`: `prompt`, `completion` | Tokens, for cost |
| `detective_llm_cached_tokens_total` | counter | `purpose` | Prompt tokens the provider served from its cache, part of `detective_llm_tokens_total{kind="prompt"}`. Each round of a triage sends its conversation again, so most of a triage's prompt can be; a provider that prices cached input lower charges less for it. 0 when the provider doesn't say |
| `detective_llm_reasoning_tokens_total` | counter | `purpose` | Completion tokens the model spent reasoning, part of `detective_llm_tokens_total{kind="completion"}` and billed as output. 0 when the provider doesn't say |
| `detective_llm_cost_total` | counter | `purpose`; `currency`: [`llm.currency`](configuration.md#llm) | What the requests cost: at the model's price in `llm.prices`, or, for a model without one, as the provider reported, as OpenRouter does. Its increase a day is the day's spend |
| `detective_llm_unpriced_requests_total` | counter | `purpose` | Requests with no cost: their model has no price in `llm.prices`, and the provider reported none. Above 0: give the model a price |
| `detective_llm_request_duration_seconds` | histogram | `purpose`, `result` | How long LLM requests took, retries and waiting for `requests_per_minute` included, with the trace as exemplar |
| `detective_llm_errors_total` | counter | `purpose`; `class`: `timeout`, `canceled` (Detective stopped waiting, as when it stops), `rate_limited` (429), `quota` (the provider's spending limit or credit is spent: a 402, or a 429 that says so; not retried, and LLM requests pause for 15 minutes before one tries again), `server` (5xx), `client` (another 4xx: the request or its credential), `response` (an answer that wasn't one), `transport` (no answer) | Failed LLM requests, once retries ran out, by whose end the failure is |
| `detective_llm_pacing_wait_seconds` | histogram | `purpose` | How long each attempt waited for `requests_per_minute`. Long waits: the limit, not the model, makes triage slow |

## Delivery

| Metric | Type | Labels | What it says |
|---|---|---|---|
| `detective_notify_decisions_total` | counter | `decision`: `notify` (a new alert, also for a finding whose alert ended early), `changed` (an alert that's out changes), `shadow`, `daily_cap`, `not_anomaly`, `low_confidence`, `below_min_severity`, `suppressed` (a `quiet` suppression rule matched), `enriched` (the judgement saw an alert from the webhook at least as severe as the verdict: its [enrichment](alerts.md#the-enrichment) goes instead), `noise` (a person marked the candidate noise, and this judgement isn't more severe), `cap_freed` (a finding the daily cap held back, sent once it had room) | What the notification gate decided for each judgement. `shadow` per day is what turning shadow mode off would send; `daily_cap` means `max_per_day` held one back |
| `detective_suppressed_total` | counter | `rule`: the configuration's suppression rules; `action`: `quiet`, `skip_triage` | Candidates a suppression rule held back. A rule that keeps catching candidates is working; one that catches none for weeks can go. A sudden rise for one rule: its match is broader than meant, or the noise grew |
| `detective_notifications_total` | counter | `result`: `ok`, `error` | Sends to Alertmanager |
| `detective_notifications_resolved_total` | counter | `reason`: `ended` (with its finding), `rejudged` (a judgement again didn't notify), `rechecked` (the check of an alert that fired `rejudge_after` since the last judgement didn't notify), `noise` (marked noise, or judged again no more severe than what was) | Findings' alerts resolved; in shadow mode, those that would have been. `rejudged` close to the notifications sent: what notifies is often judged harmless once more is known, so the first judgements are too eager. `noise` growing: people mark what notifies as noise, so a suppression rule or a higher `min_severity` would spare them |
| `detective_alertmanager_posts_total` | counter | `alertmanager`: `alertmanager[0]`, `alertmanager[1]` and so on, in the configuration's order; `result`: `ok`, `error` | Posts to each Alertmanager. A send works when any of them took it; this says which one fails |
| `detective_notifications_unsent` | gauge | — | Findings whose notification failed and is tried again each evaluation |
| `detective_annotations_written_total` | counter | `op`: `created`, `updated`, `deleted` | Grafana annotations written |
| `detective_annotation_errors_total` | counter | — | Annotation writes that failed |
| `detective_annotations_unwritten` | gauge | — | Candidates whose annotation's last write failed. Detective writes each again at every evaluation, as the candidate is then, for up to an hour; a restart forgets them. Above 0 for more than a few minutes: Grafana is failing or refusing writes, and its annotations lag behind |
| `detective_annotations_given_up_total` | counter | — | Annotation writes given up after an hour of failures; such an annotation stays as Grafana last took it, such as open-ended or without its verdict, while the web UI and alerts are right |

## Metric ML

With `metricml.enabled`. The models take their samples pushed, by `remote_write`; they query the metrics store only for the history of series new to them, with `metricml.backfill`.

| Metric | Type | Labels | What it says |
|---|---|---|---|
| `detective_metricml_ready` | gauge | — | 1 once the start has restored the models and they take pushes, seconds after it |
| `detective_metricml_restored_series` | gauge | — | Series whose models the start restored from the store. Well under `detective_metricml_series` after a restart: the saved states were too old (over two days) or couldn't be read, and those series learn again |
| `detective_metricml_resumed_series` | gauge | — | Series the start put back where they stood at the last stop, their runs going on. 0 after a crash, or a stop whose save failed: each series is then unscored for its first 9 samples. Well under `detective_metricml_restored_series`: the stop saved only some (its log's `positions saved` line says how many) |
| `detective_metricml_backfill_waiting` | gauge | — | Series new to the models waiting for their history to be read, with `metricml.backfill`. A jump when Prometheus sends new series, back to 0 as the backfill reads them |
| `detective_metricml_backfill_oldest_seconds` | gauge | — | How long the series that has waited longest for its history has waited; 0 when none waits. Rising while the waiting fall: a large backlog read at `metricml.backfill_rate`. Rising while they don't: the reads fail (`detective_metricml_backfilled_series_total{result="failed"}`) |
| `detective_metricml_backfill_remaining_seconds` | gauge | — | How long reading the series waiting should take at `metricml.backfill_rate` and `backfill_query_rate`, from each waiting group's size; 0 when none waits. A lower bound: queries the metrics store answers slower than the pace allows take longer. The Status page shows it too |
| `detective_metricml_backfilled_series_total` | counter | `result`: `found` (its history read and taken), `empty` (in the metrics store with nothing to learn from, such as a summary's quantile that is NaN throughout, or a mean whose count didn't rise), `not_found` (not in the metrics store), `failed` (its group's read failed, counted at each try) | What became of the new series' backfill. Each but `failed` is saved, so a restart doesn't read it again. `empty` and `not_found` learn from their pushes. `not_found` for most: the series' labels as pushed differ from the store's, such as relabelled ones; `failed` rising: the metrics store errs or times out, and the Status page says why |
| `detective_metricml_backfill_queries_total` | counter | — | Queries the backfill made to the metrics store, one at a time, each reading up to a day of a group's history. Its rate stays under `metricml.backfill_query_rate` |
| `detective_metricml_backfill_points_total` | counter | — | Points the backfill read from the metrics store. Its rate stays under `metricml.backfill_rate` |
| `detective_metricml_forgotten_series_total` | counter | `reason`: `silent` (sent nothing for `metricml.forget_after` while the rest of their data came, or their HA cluster sent nothing for a week), `full` (the models held more than `metricml.push.max_series`, and these had sent nothing longest) | Series let go, their models, memory and saved state dropped. A rise in `silent`: series replaced, such as containers recreated or a host gone. `full` above 0: more series come and go within `forget_after` than `max_series` leaves room for; raise it, or send fewer series. One that comes back is new again, and the backfill reads its history |
| `detective_metricml_saved_series_total` | counter | — | Series' states saved to the store, every 10 minutes and at a stop: each series about once a training, every 3 hours. `detective_store_errors_total{op="metricml"}` counts the checkpoints that failed |
| `detective_metricml_evaluation_seconds` | gauge | — | How long the models took at the last evaluation. Over half the evaluation interval for ten evaluations, the Status page says so: too many series for the CPUs |
| `detective_metricml_push_samples_total` | counter | `result`: `accepted` (taken for the models), `duplicate` (a step's sample again, or a second sample in one step), `out_of_order` (older than one taken), `stale_marker` (Prometheus marking a series gone), `other_replica` (from an HA replica not elected), `over_cap` (a new series over `metricml.push.max_series`), `unsupported` (native histogram samples and exemplars), `unpaired` (a `_sum` or `_count` whose other half of the scrape didn't come), `out_of_bounds` (more than 10 minutes after the request or a day before it: a clock gone wrong, or times in another unit), `label_limit` (a series with more than 64 labels, or more than 4 KiB of names and values), `invalid_name` (a series without a metric name, or with an empty or non-UTF-8 name or label name) | What became of the pushed samples. `accepted` at about the series' scrape rate; `other_replica` about as much again for an HA pair; `over_cap` above 0: raise `max_series` or send fewer series |
| `detective_metricml_push_series` | gauge | — | Pushed series taken now, those that sent a sample in the last 15 minutes. Against `metricml.push.max_series`: how close the cap is |
| `detective_metricml_push_failovers_total` | counter | — | Times another HA replica was taken after the elected one went silent for longer than `metricml.push.failover` (90 s by default): a Prometheus restarting, or failing to send; at a start, the replica the last run took not sending |
| `detective_metricml_remote_write_bytes_total` | counter | `stage`: `compressed` (as sent), `decoded` | The volume of `remote_write` requests. Requests by status are `detective_http_requests_total{route="/api/v1/write"}`: 204 taken, 400 broken, 404 the learned models off, 413 too large, 415 another version, 503 busy, starting or stopping |
| `detective_metricml_remote_write_seconds` | histogram | — | How long a request took to decode and give to the models. Rising toward seconds: the models are busy, and Prometheus's queue backs up |
| `detective_metricml_series` | gauge | — | Series modelled. A jump: Prometheus sends more, such as a new host or containers |
| `detective_metricml_models` | gauge | — | Models in all the series' rings: up to 18 a series. Well under 18 a series for long: series too young, too gappy or too anomalous to train |
| `detective_metricml_anomalous_series` | gauge | — | Series anomalous now. Against `detective_metricml_series`: the share of the stack that's unusual; a spike across many series is a stack-wide event, or a model problem after a change |
| `detective_metricml_samples_scored_total` | counter | — | Samples the models scored |
| `detective_metricml_bits_total` | counter | `bit`: `kmeans` (shape), `level` | Samples the models found unusual. Against `detective_metricml_samples_scored_total`: about 1% is normal; much more and the models are too sensitive for these series |
| `detective_metricml_trainings_total` | counter | `outcome`: `trained`, `absorbed` (learned a new normal after a day anomalous), `kept_old` (the window was mostly anomalous; only once a series has 3 models, as its first ones train on everything), `too_few` (too few values) | Model trainings. Many `kept_old` or `absorbed`: series changing for good, such as after a deploy |
| `detective_metricml_retyped_total` | counter | `to`: `rate` (a counter its exporter typed as a gauge), `gauge` (back, as it fell like a gauge) | Series whose behaviour changed how they're modelled. Steady `gauge`: gauges that only rose while first watched |
| `detective_metricml_signals_total` | counter | `tier`: `join` (opened, joining others' candidates only), `open` (promoted to open candidates of their own), `capped` (held back by `metricml.max_candidates_per_day`), `habitual` (held back as their family's habitual on its entity, `metricml.habitual_days`), `join_only` (held back as their family is in `metricml.join_only`), `change` (held back as they began just after a change on their entity) | Signals the models raised. `open` a day against the cap, and `capped` above 0: the open conditions are too loose for the cap. `habitual` is the anomalies that are routine where they happen; `change`, the shifts deploys and restarts make |
| `detective_metricml_habitual_families` | gauge | | Families habitual now, each on its entity: their signals active there on `metricml.habitual_days` of the 7 days before, so they only join. A rise is new routines, such as a new job; a family that stays habitual for weeks is one the models never find ordinary |
| `detective_metricml_open_signals` | gauge | `tier`: `join`, `open` | Signals open now |
| `detective_metricml_candidates_total` | counter | `role`: `alone` (only its signals), `led` (one of its signals opened it, and other detectors' joined), `joined` (its signals joined another detector's) | Closed candidates the models' signals took part in: what they add over the catalogue. `alone` is what nothing else found; `joined`, evidence for others' candidates. The web UI's Overview has their findings' verdicts and feedback |

## Alerts

With `alerts.enabled` ([Investigating alerts](alerts.md)).

| Metric | Type | Labels | What it says |
|---|---|---|---|
| `detective_alerts_received_total` | counter | `status`: `firing`, `resolved`; `outcome`: `taken`, `own` (Detective's own alerts), `ignored` (by `alerts.ignore`), `unknown` (a resolve of an alert not held) | Alerts in the webhook's notifications. Flat while alerts fire: Alertmanager's route doesn't reach Detective. Many `own`: a route sends Detective's alerts back to it |
| `detective_alerts_firing` | gauge | — | Alerts held as firing |
| `detective_alerts_signals_total` | counter | `as`: `open` (may open a candidate of its own), `join_only` (beyond `alerts.max_per_day`) | Signals the alerts made. Any `join_only`: an alert storm, or a cap too low for the alerts you route |
| `detective_enrichments_total` | counter | `result`: `sent` (first sent), `updated` (a later judgement, more of the rule's alerts, or one firing again), `resolved`, `error` (Alertmanager didn't take it), `shadow` (kept under `notify.shadow`), `daily_cap` (not sent, over `alerts.enrichment.max_per_day`) | The judgements sent beside the alerts. `error` growing: Alertmanager refuses them, as `detective_notifications_total{result="error"}` would say for findings |
| `detective_alerts_ended_total` | counter | `why`: `resolved` (Alertmanager sent the resolve), `gone` (an Alertmanager's API listed it, and none does any more), `forgotten` (unheard for `alerts.forget_after`) | Alerts held that ended. Many `gone` or `forgotten`: resolves aren't reaching Detective, such as `send_resolved: false` |

## The store, the server and Detective's own telemetry

| Metric | Type | Labels | What it says |
|---|---|---|---|
| `detective_store_bytes` | gauge | `table`: the store's tables | The size of each table, with its indexes and TOAST, every 10 minutes |
| `detective_store_rows` | gauge | `table`: the store's tables | Rows in each table, every 10 minutes |
| `detective_snapshot_bytes` | gauge | `kind`: `baselines`, `log_rates` | The size of what a restart starts from, every 10 minutes |
| `detective_store_seconds` | histogram | `op`: `candidate`, `finding`, `cursor`, `templates`, `baselines`, `classifications`, `metricml` (the learned models' saved states), `alerts` (the alerts from the webhook), `traces` (the error patterns the trace detector knows), `read`, `lock`; `result`: `ok`, `error` | How long store calls took. `read` includes the web UI's and the API's; `lock` is the check before each evaluation that this Detective still holds the database's lock. A rise is the database or the network to it slowing down, and shows here before evaluations slow |
| `detective_store_errors_total` | counter | `op`: `candidate`, `finding`, `cursor`, `templates`, `baselines`, `classifications`, `metricml`, `alerts`, `traces`, `read` | Store reads and writes that failed. Any is worth a look: findings may not have been kept. Those cut short by a stop don't count |
| `detective_http_streams` | gauge | — | Event streams open now: the web UI's live displays of the learned models (`/api/metricml/stream`), one an open Metric ML page or showcase; at most 32, and a page refused one, with a 503, polls instead. A stream's request counts in `detective_http_requests_total` when it ends |
| `detective_http_requests_total` | counter | `route`: the API's routes, such as `/api/findings/{id}`, `/healthz` and `/metrics`; `ui` for the web UI's pages; `unrouted` for a request no route matched; `code` | Requests the server answered. Code `499` is a request whose client went away before the answer, such as a page left while it loads: not a failure |
| `detective_auth_refused_total` | counter | `reason`: `no credential`, `wrong credential`, `no client certificate`, `unknown host` | Requests to the API, the web UI or `/metrics` refused for their credential, or, without `server.auth`, for a host that isn't one of Detective's names. `no credential` is how a browser learns to ask for a password; a stream of `wrong credential` is someone guessing, or a client with an old password; `unknown host` is a client using a name missing from `server.allowed_hosts`, or a web page trying to reach Detective through someone's browser |
| `detective_logged_lines_total` | counter | `level`: `TRACE`, `DEBUG`, `INFO`, `NOTICE`, `WARN`, `ERROR`, `CRITICAL`; `component`: the [logging](observability.md#logging) components, `none` for lines without one | Lines Detective logged, counted from its metrics' start. Its log volume, and ERROR and CRITICAL lines to alert on |
| `detective_spans_total` | counter | — | Spans recorded for export, when tracing is on |
| `detective_spans_exported_total` | counter | `result`: `ok`, `error` | Spans sent to the tracing endpoint. What it lacks of `detective_spans_total`, the queue dropped |
