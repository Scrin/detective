# Detective

Detective watches an LGTM stack (Loki, Grafana, Tempo, Mimir) and reports the few anomalies that matter, each backed by checked evidence. Cheap statistical detectors find the clues, an LLM judges them, and code verifies the LLM's claims before anything is notified through Alertmanager or Grafana annotations.

It is self-hosted: one static binary in a slim multi-arch image, one YAML file, a PostgreSQL database for its store, and any OpenAI-compatible LLM endpoint.

**Getting started:** the [quickstart](docs/quickstart.md) sets it up with Docker Compose, and the [configuration reference](docs/configuration.md) describes every setting.

> **Status:** early, before 1.0, and running against a real stack daily. Detection, LLM triage with tools, verification, notifications through Alertmanager (shadow mode by default) and Grafana annotations work, as do the web UI with feedback, suppression rules and comparing models (`detective eval`). The learned models of metric series (`metricml`) are experimental. Until 1.0, a minor release (0.x) may change the configuration or the API: read its release notes before upgrading.

## Commands

| Command | What it does |
|---|---|
| `detective run` | Watches the stack: evaluates every detector each minute, groups related signals into candidates with the changes before them, stores them and shows them as Grafana annotations. Serves `/healthz`, `/metrics`, the API at `/api`, and the [web UI](#web-ui) when it's turned on. |
| `detective backtest` | Runs the same detectors over history (`-from`, `-to`) and reports the candidates they would have raised, per day. `-triage N` also triages N of them with the LLM, each as it looked when it opened. Use it to tune before running live. |
| `detective investigate` | Asks the LLM what happened to something over a time window, such as `-entity host=web1 -from "2026-11-05 14:00" "why was it slow?"`. It starts from what Detective stored and uses the same read-only tools as triage. |
| `detective findings` | Lists recent findings: verdict, severity, whether they were notified, and their feedback. `-show ID` prints one in full, with the evidence the LLM saw and what the verifier dropped. |
| `detective feedback` | Records a finding as `useful`, `noise` or `wrong-cause`, with an optional note. The web UI does the same. Triage of the same problem later, the same signal on the same thing by any detector, sees the label, not the note. |
| `detective rules` | Lists the suppression rules with what each held back in the last 30 days, and the rules people's noise feedback suggests, as YAML to add to the configuration. `-suggest` prints only that YAML. The web UI's Rules page shows the same. |
| `detective eval` | Judges the labelled findings again with other models, endpoints or prompts, and scores each against the labels. See [Comparing models and prompts](#comparing-models-and-prompts). |
| `detective metricml replay` | Experimental: runs learned models of the series `-select` picks over history (`-from`, `-to`), as Netdata's ML does: a ring of small k-means models per series and a check of its usual range. Reports how often each job's and family's series flag, the signals a day it would raise at a few thresholds, and whether the store's labelled findings (or `-findings`, a file of them) and the metrics store's alerts had a signal on their host. `-rollup` compares several settings in one run; `-cache` keeps what it read, for reruns that query nothing. Reads only. Live, `detective run` runs the same models with `metricml.enabled`, on every series Prometheus's `remote_write` sends to `/api/v1/write`, as they're scraped (see the configuration reference). |
| `detective serve` | Serves the API and, with `-web-ui`, the web UI over a store, without watching anything: for browsing a copy of a store, and for developing the UI. |
| `detective check` | Connects to the store and every configured backend and reports each step: DNS, TCP, TLS, client certificate, authentication, API path; for the store, its version and whether Detective's tables are there or can be. Then probes optional features (Loki patterns, span metrics, TraceQL metrics), history depth, scrape interval, Grafana datasources and permissions, and which Alertmanager receiver each severity would reach. Exits non-zero on any failure. |
| `detective discover` | Lists the entities in Loki, the metrics store and Tempo, suggests an `entities` configuration, and flags entities labelled differently across sources. |
| `detective probe` | Tests the LLM endpoint: plain answers, thinking and how to turn it off, `response_format`, and native tool calling. Suggests `llm.features`. `-burst N` measures the real rate limit. |
| `detective healthcheck` | Asks a running Detective whether it's healthy; the image's `HEALTHCHECK` uses it, as there's no curl. |
| `detective inject` | Pushes a synthetic shop's logs, metrics and traces, with faults, to an OTLP endpoint: for demos and integration tests. |
| `detective version` | Prints the version. |

The commands that read the configuration take `-config` (default `detective.yaml`) and `-log-level`; `-h` lists each command's flags.

## Configuration

Every key is in the [configuration reference](docs/configuration.md). Start from the [quickstart](docs/quickstart.md)'s minimal configuration; [`deploy/detective.example.yaml`](deploy/detective.example.yaml) shows the common keys with comments.

## How detection works

- **Metrics:** a shipped catalogue of PromQL (node_exporter, cAdvisor, kubelet, kube-state-metrics, span metrics, the telemetry pipeline's own metrics) feeds six detectors: deviation from the usual range at this time of day, level shifts, forecasts of disks, memory and volumes filling, absence, crash loops and pipeline health, including remote-write lag. Baselines come from the metrics store's own history, so there's no learning period.
- **Logs**, for the scopes you list: volume per entity through the same detectors; a template miner (Drain) that flags error messages never seen before and error templates far above their usual rate; and curated signatures such as a full disk, I/O errors and the OOM killer.
- **Changes:** restarts, version and image changes, configuration reloads and Grafana annotations are attached to the candidates that follow them.
- **Candidates** group signals on the same workload, host or group, and say when the same thing happened at this time on earlier days. Evidence that only joins, such as the learned models' signals, draws nothing else in, and a signal without a host, such as a trace service, brings no other host into its candidate; it joins the same workload on a host only when they start within half an hour of each other, as it names that workload on every host.
- **Triage:** the LLM gets an evidence pack that code builds and redacts: the signals and their series, what a signal's total is made of (split by a label its query adds up over, such as the host each request was for, to tell a part that moved from a mix that changed), log examples with the lines around the first one and counts of the values their fields take, a learned model's signal's series against the range its models saw, changes, recurrence, alerts, neighbouring problems, earlier findings for the same problem (by any detector) with their feedback, and Detective's own requests to the backends it reads, so load it caused, such as reading its history at start, isn't mistaken for a problem. It may make a few read-only queries (the metrics that exist and their labels, PromQL, a scope's logs as templates, traces, alerts), then gives a verdict: `anomaly`, `expected` or `inconclusive`, with severity, causes citing the evidence, and next checks.
  - **When:** a candidate is judged 3 minutes after it opens, later while signals keep joining it (3 minutes after the last, at most 15 minutes after it opened), and at once when it's critical.
  - **Judged again:** when signals it didn't have join a candidate after its verdict, it's judged again, so a new problem next to a harmless one isn't lost in it. The pack says which signals joined since and the feedback the earlier judgement got, but not its verdict, so the new one stands on the evidence. A candidate is judged again at most every 30 minutes, at once for a critical signal, and four times in all. After the fourth, the candidate is sealed: a signal that would join it opens a candidate of its own, which is judged, and only the candidate's own signals still come back to it, such as after a restart. The finding keeps its ID; its earlier judgements, each with its own feedback, show on its page, and `detective_rejudgements_total` counts them.
- **Verification:** code checks the verdict before it goes anywhere. Causes must cite real evidence, quote it verbatim and get its numbers right, or they're dropped; a quote, number or time cited from the wrong item gains the item that holds it. `critical` needs deterministic evidence, such as a full disk; the LLM's judgement alone stops at `warning`. Low-confidence findings are stored, not notified.
- **Notifications:** outside shadow mode, an anomaly at `notify.alertmanager.min_severity` or above, and not of low confidence, goes to every configured Alertmanager, up to `max_per_day` a day, and is sent again while it's open. A finding judged again that becomes notifiable notifies then; one judged again at another severity moves its alert to it; one judged again lower keeps its alert until its candidate ends. A notification that fails to send is tried again each evaluation, until it goes or its candidate ends. A candidate critical on its own evidence, such as a disk about to fill, that the LLM hasn't judged within 30 minutes notifies as `untriaged` at `critical`; its triage goes on, and its verdict follows as a judgement again does. Alerts are sent with an `endsAt` an hour ahead and again each evaluation, so a restart or a slow deploy doesn't resolve them; a finding that ends is resolved at once. Its labels are `alertname=DetectiveFinding`, the severity, the entity's labels and a short `finding` ID; its annotations hold the title, a description with the causes, the triage's `trace_id`, an `explore_url` that opens the finding's primary signal in Grafana's Explore (narrowed to its series), and, with `server.external_url`, a `finding_url` to its page in the web UI, which is also the alert's `generatorURL`.
- **Suppression rules:** problems people have judged not worth their attention again can be held back by rules in the configuration (`suppress`): a log template, a signal, or every signal on the entities its labels pick, such as a sandbox host, either `quiet` (judged, never notifies) or `skip_triage` (not judged, so no LLM cost), each until a date. A candidate is held back only when every signal in it matches a rule, so a real problem next to known noise is triaged and notifies as usual; and never a critical one, unless the rule says so. The web UI names the rule on what it held back, `detective_suppressed_total` counts it, and `detective check` warns as a rule nears its end. Noise feedback suggests rules: two findings of a problem marked noise, and none useful, and the Rules page and `detective rules` offer the narrowest rules that hold its candidates back. See the [configuration reference](docs/configuration.md#suppress).
- **Redaction:** secrets are always masked. IPs, emails, URLs, patterns of your own (`mask_patterns`) and the values of labels you name (`mask_labels`, such as a home automation entity's `friendly_name`, in the jobs you name or every job's, beside the label's name and, once Detective has seen them in its series, anywhere in the text, unless a value is a single plain word) are replaced with stable placeholders before anything reaches the LLM, when `redact` turns them on (`mask: [ip, email]`); a scope can add masks of its own, which apply to all text the LLM sees too. `url` masks whole links, also JSON-escaped or percent-encoded inside another URL, such as the pages a chat server's users preview; request paths without a scheme stay.

## Running

The [quickstart](docs/quickstart.md) runs it with Docker Compose. The image runs `detective run` by default.

Scrape `/metrics` and load [`deploy/prometheus/detective-rules.yaml`](deploy/prometheus/detective-rules.yaml): it alerts when Detective stops evaluating, its LLM requests all fail, triage falls behind, its queries fail, it can't write its store or send notifications, Grafana turns its annotations away, it logs errors, someone guesses its password, it's asked for by a name that isn't its own, the daily cap holds findings back, or, with `metricml`, the learned models take no pushed samples, are slow, can't read new series' history or hit their own daily cap. [`docs/metrics.md`](docs/metrics.md) describes every metric: its labels, their values and what a change in it means. [`deploy/grafana/detective.json`](deploy/grafana/detective.json) is a dashboard of the same metrics: the funnel from signals to notifications, what's detected, correlated and triaged, inside triage (tool calls, endings, the verifier, evidence), LLM use and cost, the logs read per scope, delivery, the learned models with their push and backfill, and Detective's own health. It needs only the metrics store.

**Restarts.** Detective saves each signal's baseline history in its store (every 6 hours and when it stops), and what it learned of its log templates' usual rates (every 10 minutes and when it stops). A restart reads only what's newer, instead of two weeks of history from the metrics store and Loki and a day of log lines. History saved with other settings, such as a changed signal query, entity mapping or scope, is read again whole; so is all of it when the store is empty. On a stack with about 1,700 series of two weeks, the saved history is at most about 20 MB. The detectors' state is saved with the history, so a signal open at the stop stays open after the restart, under the looser condition for staying open rather than the one for opening, and candidates open at the stop carry on with their findings and annotations. A signal whose state wasn't saved, as after a crash, ends at the stop; when it opens again within 30 minutes, it joins its candidate instead of starting another. Either way a restart doesn't triage, annotate or notify the same problem twice. A candidate whose signals don't come back in that time ends at the stop, and one that had already gone quiet ends where it did, as without the restart.

The image runs as UID 65532 with no shell, on amd64 and arm64. It writes nothing to disk, so it runs with a read-only root, no volume, no capabilities and no privilege escalation, as the quickstart's Compose file has it; CI runs every image that way. Secret files must be readable by that UID; for files only you can read, such as a `0600` key, run it as your own user (`--user "$(id -u):$(id -g)"`, or `user:` in Compose).

**The store** is a PostgreSQL database (15 or newer) of Detective's own: candidates, findings, feedback, log templates and the history saved for restarts. Detective creates and updates its tables at start, and waits for the database when it can't reach it. One `detective run` uses a database at a time: a second waits until the first stops. Back the database up as you would any other, with your provider's backups or `pg_dump`; the backups hold evidence, LLM transcripts and people's notes, as the database does. The [configuration reference](docs/configuration.md#store) has the settings.

## Comparing models and prompts

`detective eval` takes the findings people gave feedback on and asks each variant to judge them again. Useful findings should notify; noise and wrong-cause ones shouldn't. For each variant it reports how many useful findings would notify, how many of the others would, the useful share (of the answers that would notify, how many are on useful findings), and the tokens and time it took; then every case's answers side by side.

- **Variants** come from a file given with `-variants`, such as [`deploy/eval-variants.example.yaml`](deploy/eval-variants.example.yaml): the config's model, another model on the same endpoint (`model`), another provider (a whole `llm` section, as in the config) or another prompt (`prompt`, a file). Without `-variants`, the config's `llm` is the one variant.
- **By default** each variant judges the stored evidence of each case, the tool answers included, in one request with no tools: every variant sees the same evidence, and none sees an earlier verdict. It needs only the store and the models.
- **`-live`** triages each case again as it looked when the live loop triaged it: today's evidence, and tools that see nothing later. It reads the stack as `backtest -triage` does, and also measures how well a model uses the tools. Both rebuild Detective's own requests and starts from the metrics it exports about itself, so the evidence of its own load is there as it was live; that needs Detective's `/metrics` scraped into the metrics store, and without it a WARN says the replays go without.
- **`-runs N`** judges each case N times. Models answer the same question differently from one time to the next; the unsteady column counts the cases whose answers disagreed on notifying.
- **`-parallel N`** lets N variants judge at once, each still one case at a time and at its own `requests_per_minute`, so a comparison takes about as long as its slowest variant rather than all of them added up. The report is the same; only the progress lines come in another order.
- `-cases` names findings to judge, labelled or not; `-since` keeps the recent ones; `-out` writes every answer as JSON lines.
- **A finding judged again** is a case for each judgement that got feedback: its earlier ones are named with `#n`, such as `5705f316#1`, with the candidate as that judgement saw it.

The evidence goes to every variant's endpoint, redacted again with the config's current masks, which may cover more than when it was stored. Labelling findings in the web UI over time is what gives the comparison its weight.

## Logging

`run` and `serve` log JSON lines to stdout (or text, with `log.format: text`); the other commands log text to stderr, at WARN unless `-log-level` says otherwise. Each line has a `level`, a short, stable `msg` naming the event, and the `component` that logged it, with the details in attributes.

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

The components are `runner`, `detect`, `intake`, `correlate`, `triage`, `classify`, `llm`, `query`, `notify`, `annotate`, `server`, `store`, `tracing` and `metricml`. `-log-level` overrides `log.level`.

Levels can change while Detective runs, without a restart: on the web UI's Status page, or with `PUT /api/log`, which needs the same auth as the rest of `/api`. A change reverts to the configured levels by itself, after an hour unless the request says otherwise and after a day at most, so a forgotten TRACE can't fill the disk:

```sh
curl -X PUT -H 'Content-Type: application/json' -d '{"level": "info", "components": {"llm": "debug"}, "for": "30m"}' http://localhost:8080/api/log
curl -X DELETE http://localhost:8080/api/log    # back to the configured levels now
```

Secrets are never logged. Neither are feedback notes, which can name people: a feedback line says whether there was one. Raw log lines and the LLM's text appear only at TRACE. Durations are Go duration strings (`"1.5s"`), which LogQL's `unwrap duration(…)` reads. Grafana colours NOTICE like INFO.

```logql
{container="detective"} | json | level=~"NOTICE|WARN|ERROR|CRITICAL"   # what needs a look
{container="detective"} | json | msg="summary"                         # the hourly summaries
```

## Tracing

Detective can record its own work as OpenTelemetry traces and send them over OTLP/HTTP (protobuf) to Tempo, an OpenTelemetry Collector or anything else that takes OTLP. It's off by default.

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

Without a `tracing` section, the standard variables work instead: `OTEL_EXPORTER_OTLP_ENDPOINT` (or `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`), `OTEL_EXPORTER_OTLP_HEADERS`, `OTEL_EXPORTER_OTLP_CERTIFICATE` and the client certificate and key, `OTEL_SERVICE_NAME`, `OTEL_RESOURCE_ATTRIBUTES`, `OTEL_TRACES_SAMPLER` and its argument, `OTEL_INSTRUMENTATION_GENAI_CAPTURE_MESSAGE_CONTENT=true` for the LLM's messages, and `OTEL_SDK_DISABLED`. The section wins when both are there. Only the `http/protobuf` protocol is supported: Detective carries no gRPC. `detective check` tests the endpoint with an empty export.

**What's traced:**

| Trace | What's in it |
|---|---|
| `evaluate`, every minute | A `detect <signal>` span per signal with its queries under it, signals opened, closed and held back as events; `read logs <scope>` per scope; `correlate`; the annotation writes and notifications |
| `invoke_agent triage`, per candidate | `build evidence`, a `chat <model>` span per LLM request, `execute_tool <name>` per tool call with its queries, and `verify`; it ends with the verdict. Linked to the evaluation that found the candidate |
| `classify templates` | The batch of log templates and the `chat` span that classified them |
| `start` | Opening the store, pruning signals, reading log history, resuming candidates left open |
| HTTP requests | A SERVER span per API and web UI request, named by route; `/healthz` and `/metrics` aren't traced |
| CLI commands | `backtest`, `investigate`, `check`, `discover` and `probe` each make one trace of the whole run |

LLM spans follow OpenTelemetry's [GenAI conventions](https://opentelemetry.io/docs/specs/semconv/gen-ai/): `gen_ai.request.model`, token usage, finish reasons and, with `capture_llm_content`, `gen_ai.system_instructions`, `gen_ai.input.messages` and `gen_ai.output.messages`. The messages are what the provider gets, redacted, but in your tracing backend anyone who can read traces can read them, evidence and all, so they're off unless you turn them on. Tempo cuts attributes over 2 KB by default. `llm.provider_name` names the provider (`gen_ai.provider.name`), by default `base_url`'s host. Retries and waits for the request limit are span events.

**Joining the rest of the stack.** Every request Detective makes carries W3C `traceparent`, so a backend that traces, such as Mimir or a reverse proxy in front of it, puts its spans under Detective's: one evaluation's trace shows each query down to the storage it read. Requests to Detective that carry `traceparent`, such as from a tracing reverse proxy, continue the caller's trace and follow its sampling decision. `propagate: false` keeps the backends' traces separate.

Bulk reads are the exception: the baselines' history at start, counting each signal's series, the log history read at start, and everything `backtest` reads. Their backends' spans would make one trace of tens of megabytes, more than a tracing backend keeps (Tempo drops a trace's spans past 5 MB by default, and Detective's own arrive last), so those requests carry no trace context and the backends trace them separately.

**Linking:**

- Log lines written inside a sampled trace carry `trace_id` and `span_id`. A Loki derived field on `"trace_id":"(\w+)"` turns them into links.
- A finding records its triage's trace: in the API and web UI, and as the `trace_id` annotation of its alert.
- `detective_query_duration_seconds` and `detective_llm_request_duration_seconds` carry the trace as an exemplar. While tracing is on, `/metrics` serves the OpenMetrics format, which exemplars need; the scraper must keep them, such as Prometheus with `--enable-feature=exemplar-storage` and `send_exemplars: true` on remote write.

**Volume.** On a stack of about 30 signals, an evaluation is about 100 to 150 of Detective's own spans, and the backends' spans join it: with Mimir tracing its queries, an evaluation's trace is about 1,200 spans and 1 MB. A triage is about 20 spans. LLM messages add a few megabytes a day at 25 triages and 100 classification batches. `evaluation_sampling` and `propagate` are the knobs, and `detective_spans_total` and `detective_spans_exported_total{result}` count what's recorded and sent. Export never holds up detection: spans queue, are sent in batches, and are dropped when the endpoint stays down, with a WARN at most once a minute.

**Backend limits.** Tempo cuts any attribute longer than 2 KB by default (`distributor.max_attribute_bytes`), which cuts LLM messages short: a triage request is typically 10 to 50 KB. Raise it, for example to `131072`, to keep them whole. A proxy in front of the endpoint may limit the request body; Detective's batches are gzip-compressed and usually well under a megabyte.

```traceql
{ resource.service.name = "detective" && name = "evaluate" && duration > 30s }    # slow evaluations
{ resource.service.name = "detective" && span.detective.candidate = "<id>" }     # one candidate's triage
{ resource.service.name = "detective" && span.gen_ai.operation.name = "chat" && status = error }
```

## Web UI

Detective can serve a web UI for reviewing findings: a list of what's new, each finding with its verdict, the evidence its causes cite, what the verifier changed, the signals and the model's tool calls, and buttons for feedback. Keyboard shortcuts cover the whole review. The candidates list shows what detection found before triage, including the candidates without a finding: those waiting for triage, those Detective wasn't running to triage, and every candidate when Detective has no LLM configured. The overview shows what Detective found over a period and how well it judged it: a funnel from signals to notifications, findings and signals a day, the feedback by verdict and severity, how each triage prompt version did, the signals, entities and problems that make the most noise, how triage went, and, with `metricml`, the candidates the learned models opened alone, led or joined, with their findings' feedback against the candidates without them. In shadow mode it's how to decide when to turn notifications on: how many findings a day would notify, and how many of those were useful. The Status page leads with what's wrong with Detective now, if anything: evaluations stalled, store writes or reads failing, the LLM failing or triage falling behind, notifications unsent, annotations refused, classification behind, a signal skipped that shouldn't be, a credential over plain HTTP, and with `metricml` the learned models taking no pushes or too slow. Each says what to do and which metric to graph.

With `metricml.enabled`, the Metric ML page shows the learned models: how many series and models there are and what state they're in, charts of the last 24 hours of their numbers, each job and family's share of unusual samples and the candidates its signals took part in over the last 7 days, with their findings' feedback, and the series anomalous now. Each series has a page of its own: its values against its usual range, when it was anomalous, and its models with what each learned. A `metricml` signal on a candidate or finding lists its worst series, each with the hour before as the models saw it, against its usual range, and a link to its page; that hour is stored with the candidate, so it stays after the series moves on. The charts start again when Detective restarts. `/showcase` shows the learned models live, full screen for a TV or a spare tab; the Metric ML page's Displays tab has its wall and jury, with the same controls. The LED wall has a pixel for every modelled series, in groups, each a panel, then by job and family, calm pixels in their job's colour. The groups are each job's series at first; the wall's controls group them by another label instead, from those most series carry, such as host, or not at all, as one panel of every series, and show only the groups picked, the series without the label one group of their own. The page's address keeps the choice (`group`, and `only` once for each group shown, up to 1,000), so a TV can open straight to it; the jury's autopilot and the ticker keep to the series shown. A pixel lights amber to red when its newest sample is unusual in shape, magenta when it's outside its usual range, and fades over a couple of minutes after. A group with an open `metricml` signal is outlined; when the signal opens, a ring spreads out from its panel once and a banner names the family and entity it's about, with how many of their series are lit. The jury shows one series' models judging its newest sample in two ways: its shape, how it moves, as a wedge each against the model's bar, and its level, its value, as a lamp each on the rim that lights outside the model's range. A step to a new value that then stays flat lights every lamp but passes no bar: an anomaly in level, not shape. Under the fan, a strip colours its newest samples by the check that found them unusual, and a chart draws the series' last six hours against every model's range, so a value outside them all shows as a line clear of every band. "How it decides" on the jury, and on each series' page, explains it. Its autopilot moves, at most every 15 seconds, to the series the newest samples lit, one that has just lit before one lit a while, and stays on it while it's lit; when that goes calm, it moves to the hottest lit series it hasn't shown lately, and with none lit it tours calm ones. A click on the wall pins one; it stays pinned, by its series key, when new series lay the wall out again. Each series is named by the labels that tell it from its family's other series on its entity, such as a sensor's name or a home automation entity's friendly name: under its family in the jury, in the wall's caption and the case log, and in the wall's hover card once the pointer rests on a light a moment, which reads it from `/api/metricml/pixel`. A `metricml` signal about one series names it the same way. The crosshair glides to the jury's new series, and the other series of its family on its entity, the ones a `metricml` signal would be about, are outlined, the lit ones pulsing. On a new series, the jury's bars open from the hub one after another, the lamps light after them and the chart draws the line in from the left; on a new sample, the bars and lamps ease to their new values and the line slides along. A case log lists the autopilot's last picks with why it picked each and what the jury found; a click pins one. The ticker counts to its new numbers and gives the samples scored a minute, measured in the browser, with the last ten minutes' as a line. The motion is short and plays once; with the system's reduced motion setting, nothing moves but the lights. The wall and the jury come over a Server-Sent Events stream, `/api/metricml/stream`, as the models change: up to ten times a second, fewer when reading a frame takes long, as with very many series; after a whole frame, only the pixels that changed. Where the stream can't get through, or 32 are open already, they poll `/api/metricml/wall` and `/api/metricml/jury` every few seconds instead, and try the stream again every two minutes. The other pages poll `/api/metricml` and `/api/metricml/series`. All of them read the models as they stand, so nobody watching costs nothing; the wall's order for each way of grouping it is kept until new series come, for the 16 used last.

It's off by default. `server.web_ui: true` turns it on, at the root of Detective's address: `/metrics` stays the metrics, `/api/` the API, `/healthz` the health check, and every other path is the UI. Serve it at the root of its own host, such as `https://detective.example.com/`; a path prefix isn't supported. A reverse proxy needs no special configuration for it: pass everything to Detective. The live displays' stream needs the proxy not to buffer it: Detective's `X-Accel-Buffering: no` turns nginx's buffering off for it, and an event at least every 15 seconds keeps it inside nginx's default 60-second read timeout. A proxy that buffers responses otherwise needs buffering off for `/api/metricml/stream`; without that, the displays poll.

**Links into Grafana.** With `sources.grafana` configured, each signal in a finding links to Grafana's Explore, from an hour before it to half an hour after it ended: its query narrowed to the signal's own series, and for a log signal its entity's log streams. The finding's trace ID links to the `tempo` datasource, when Detective's tracing is on; if Detective sends its traces to another Tempo than `sources.tempo`, name that one's datasource in `links.datasource_uids.tempo`. Links open where `sources.grafana.links` says, by default the Grafana and org that Detective's API token uses:

```yaml
sources:
  grafana:
    url: http://grafana:3000             # where Detective reaches Grafana's API
    links:
      url: https://grafana.example.com   # where browsers reach it; default: url
      org_id: 2                          # the org links open in; default: org_id
      datasource_uids: { prometheus: prom-uid, loki: loki-uid, tempo: tempo-uid }
```

Each source's datasource comes from `links.datasource_uids`. When links open in the API's org, it can also come from `datasource_uids`, from the datasource the source is proxied through, or from the datasource whose URL is the source's. The token can't see another org's datasources, so links into another org need `links.datasource_uids`. Detective looks them up at start and logs what it found, and `detective check` reports each one. A source without a datasource gets no links.

**Authentication.** The UI has no users, sessions or login of its own: it uses the same `server.auth` and client certificates as the API. Anyone who reaches it can read findings, including the redacted evidence and the LLM's transcripts, give feedback and change log levels. Like Loki and Mimir, Detective expects you to put it behind authentication you choose when it's reachable beyond a trusted network. Without `server.auth`, it answers only requests addressed to its own names, so a web page someone on the network opens can't reach it through their browser by DNS rebinding; a name it doesn't know needs `server.allowed_hosts` (see the configuration reference).

| `server` setting | The web UI |
|---|---|
| No `auth` | Open to anyone who reaches its port, by its own names. Fine on a trusted network; otherwise, put an authenticating reverse proxy in front |
| `auth.basic_auth` | Works: the browser prompts for the password |
| `tls.client_ca_file` | Works with a client certificate installed in the browser |
| `auth.bearer_token_file` | Doesn't work in a browser by itself, because browsers can't prompt for a Bearer token. It works only behind a reverse proxy that authenticates people and adds the token. `detective check` warns about this |
| Behind a reverse proxy with its own auth (Basic, an OAuth proxy, single sign-on) | The recommended way to publish the UI |

`metrics_auth: false` still leaves `/metrics` open for scraping. At startup Detective logs how the UI is protected.

A minimal nginx site with Basic auth:

```nginx
server {
    listen 443 ssl;
    server_name detective.example.com;
    # ssl_certificate and ssl_certificate_key as usual

    location / {
        auth_basic "Detective";
        auth_basic_user_file /etc/nginx/detective.htpasswd;
        proxy_pass http://127.0.0.1:8080;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
    }
}
```

To leave `/metrics` to your scraper without the password, add a `location = /metrics` without `auth_basic`, restricted to the scraper's address.

The UI sends a strict Content Security Policy. Feedback is accepted only as JSON, which a page from another origin can't send without a CORS preflight that Detective never answers, so no other site can use a browser's stored credentials to give feedback.

## Development

Go 1.27, and PostgreSQL's server binaries (15 or newer) for the store's tests: they start a throwaway cluster of their own, listening only on a Unix socket, from `initdb` on `PATH` or under `/usr/lib/postgresql/<version>/bin`. To use a running server instead, set `DETECTIVE_TEST_POSTGRES` to a connection string where the tests may create databases, as CI does. No Docker needed for tests: the connection tests run in-process TLS servers that demand mTLS, Basic and Bearer auth, and the detection scenarios run against an in-process synthetic stack.

For a stack to look at, [`deploy/dev/compose.yaml`](deploy/dev/compose.yaml) runs `grafana/otel-lgtm`, `detective inject` pushing a synthetic shop's logs, metrics and traces with a fault every half hour, and Detective watching it. CI runs the same pieces as integration tests: the injector's faults must be found through real Loki queries.

```sh
go test -race -shuffle=on ./...
golangci-lint run
golangci-lint fmt
go tool govulncheck ./...
go tool actionlint
```

The web UI is a Vite, React, TypeScript and Tailwind project in [`web/`](web/), built to static files that `go build -tags embed` puts into the binary; the image always has it. A plain `go build` has no UI and needs no Node; the UI needs the Node version in [`web/.nvmrc`](web/.nvmrc). To work on the UI, run the API over a store and Vite's dev server, which proxies `/api` to it and reloads as you edit:

```sh
go run ./cmd/detective serve -store postgres://…   # the API over a store, on server.listen, by default :8080
cd web && npm ci && npm run dev                     # the UI at http://localhost:5173

npm run check                  # eslint, prettier, tsc
npm test                       # vitest, against the API's golden responses in internal/webapi/testdata
npm run build                  # into internal/webui/dist, with the web UI's third-party notices
go run ./internal/tools/notices # the Go modules' notices, in front of the web UI's
go build -tags embed ./cmd/detective
```

## Contributing

Issues and patches are welcome: [CONTRIBUTING.md](CONTRIBUTING.md) says how, and [SECURITY.md](SECURITY.md) how to
report a vulnerability privately and how to run Detective safely.

## Licence

Detective is free software: you can redistribute it and/or modify it under the terms of the GNU General Public
License as published by the Free Software Foundation, either version 3 of the License, or (at your option) any later
version (SPDX: `GPL-3.0-or-later`). It is distributed in the hope that it will be useful, but without any warranty;
without even the implied warranty of merchantability or fitness for a particular purpose. See [`LICENSE`](LICENSE)
for the full text.

It is built with Go, Go modules and, in its web UI, npm packages under their own permissive licences. Their licence and
notice files are collected into `third-party-notices.txt`: the web UI serves it at
`/third-party-notices.txt`, linked from its footer, and the image carries it in `/usr/share/doc/detective/` beside
the licence. `npm run build` writes the web UI's part, and `go run ./internal/tools/notices` puts Go itself and the Go
modules in front of it before `go build -tags embed`.
