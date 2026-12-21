# Architecture

Detective is one process, `detective run`, with one loop: every minute it reads the stack, finds what's unusual,
groups it, has an LLM judge it, checks the judgement, and tells people. Its state lives in PostgreSQL.

```mermaid
flowchart LR
    subgraph stack [Your stack]
        metrics[(Prometheus or Mimir)]
        logs[(Loki)]
        traces[(Tempo)]
    end
    push[Prometheus remote_write] -.->|experimental| learned[Learned models]
    metrics --> detectors[Detectors]
    logs --> detectors
    detectors -->|signals| correlation[Correlation]
    learned -->|signals| correlation
    correlation -->|candidates| triage[Triage: the LLM, with read-only tools]
    triage -->|verdict| verifier[Verifier]
    verifier -->|findings| notify[Notifications]
    notify --> alertmanager[Alertmanager]
    notify --> grafana[Grafana annotations]
    people[People's feedback] --> triage
    stack -. queries .-> triage
```

## The loop

1. **[Detection](detection.md):** each minute, the detectors evaluate the signal catalogue against the metrics store
   and read the log scopes from Loki; a series that does something it usually doesn't opens a signal.
2. **[Correlation](correlation.md):** signals of one problem, by workload, host or group and time, become a candidate,
   with the changes before it and whether it happened at this time on earlier days.
3. **[Triage](triage.md):** a settled candidate is judged by the LLM, from an evidence pack code built and
   [redacted](redaction.md), with a few read-only queries of its own.
4. **[Verification](verification.md):** code checks the verdict's claims against the evidence and the severity against
   what's deterministic.
5. **[Notification](notifications.md):** a finding is stored, annotated in Grafana and, outside shadow mode and when it
   qualifies, sent to Alertmanager, its alert following the latest judgement; people's feedback on it shapes later
   triage and suggests suppression rules, and noise resolves its alert at once.

Alongside the loop: the HTTP server (`/healthz`, `/metrics`, the API and the [web UI](web-ui.md)), the
[learned models](learned-models.md) fed by pushes as they come, log template classification in batches, and the
checkpoints that make [restarts](operations.md#restarts) cheap.

## What's stored

PostgreSQL holds everything Detective needs to carry on: candidates and their signals, findings with the evidence and
the LLM's transcripts, feedback, log templates and their classes, the baselines' history and detectors' state saved
for restarts, and the learned models. One `detective run` holds a lock on its database, so a second waits.

## Principles

- **Statistics find, the LLM judges, code verifies.** The LLM never decides alone what's critical, and never runs
  anything: its tools only read.
- **Time comes from a clock,** never the system's directly, so `backtest` replays history through the same code as
  the live loop.
- **Every outbound connection** goes through one layer, with Prometheus's `http_config` for authentication and TLS.
- **Polite to the stack:** queries are capped in concurrency and split into chunks, and Detective records its own
  requests, so triage doesn't mistake its load for a problem. Replays of history pace themselves and can keep what
  they read on disk ([their load](tuning.md#the-load-a-replay-puts-on-the-stack)).
- **Everything is observable:** each decision has a counter, each unit of work a span, and each event a log line
  ([Observability](observability.md)).

## The code

| Where | What's there |
|---|---|
| `cmd/detective` | The CLI, one file per command |
| `internal/config` | The configuration's schema, defaults and validation; and the tests that keep the docs complete |
| `internal/conn` | Every outbound connection, built from Prometheus's `http_config`; directly or through Grafana's datasource proxy |
| `internal/source/*` | Thin clients for Loki, the Prometheus API, Tempo, Grafana and Alertmanager |
| `internal/check` | `detective check`: step-by-step connection diagnostics and capability probes |
| `internal/inventory` | Entity presets, labels to entities, discovery |
| `internal/query` | The polite query layer: concurrency caps and chunked ranges for PromQL and LogQL, the pacing and the disk cache of history replays, and the record of Detective's own requests |
| `internal/stats` | Robust statistics: median, MAD, linear fits |
| `internal/detect` | The signal catalogue (`catalogue.yaml`), the detection engine and its detectors, and the log intake |
| `internal/logmine` | The Drain template miner, line preparation and the signature pack |
| `internal/metricml` | The learned models: features, k-means rings, signals, push, backfill and the live displays' views |
| `internal/alerts` | The alerts Alertmanager sends to the webhook: held, kept in the store, and made signals |
| `internal/traces` | New kinds of error in traces: error patterns where failures start, new on their service, made signals |
| `internal/correlate` | Grouping signals into candidates, with changes and recurrence |
| `internal/agent` | What the LLM does: template classification, evidence packs, triage with tools, the verifier; the prompts, versioned, in `prompts/` |
| `internal/redact` | What's masked before anything reaches the LLM |
| `internal/llm` | The OpenAI-compatible client (pacing, retries) and the endpoint probe |
| `internal/finding` | Findings, Grafana annotations and the Alertmanager notifier |
| `internal/suppress` | Suppression rules and the suggestions from feedback |
| `internal/store` | PostgreSQL, its migrations and the one-instance lock |
| `internal/runner` | The live loop behind `detective run`, and its metrics |
| `internal/server`, `internal/webapi`, `internal/webui` | The HTTP server, the API over the store, and the embedded web UI |
| `web` | The web UI: Vite, React, TypeScript, Tailwind |
| `internal/inject` | The synthetic shop: the in-process stack the detection scenarios run against, and `detective inject` |
| `internal/links`, `internal/promql` | Links into Grafana's Explore, and narrowing a query to one series without a parser |
| `internal/clock`, `internal/memlimit`, `internal/version` | Real and manual clocks, the soft memory limit, the build's version |
| `internal/report` | The item and section report the CLI prints |
| `internal/tools/notices` | Writes the third-party notices the binary and image carry |
| `internal/logging`, `internal/tracing` | Log levels per component, and spans of Detective's own work |
| `internal/testutil` | A throwaway PKI, guarded test servers, fake backends and a PostgreSQL database per test |
