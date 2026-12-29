# Detective

A Go service that finds anomalies in LGTM stacks: deterministic detectors produce signals, an LLM triages them, code verifies the result. See README.md for the commands.

## Commands

```sh
go build ./...
go test -race -shuffle=on ./...   # the store's tests need PostgreSQL's binaries, or DETECTIVE_TEST_POSTGRES
golangci-lint run            # v2; config in .golangci.yml
golangci-lint fmt            # gofumpt + goimports
go tool govulncheck ./...
go tool actionlint           # after editing .github/workflows

cd web && npm ci             # the web UI; Node's version is in web/.nvmrc
npm run check                # eslint, prettier --check, tsc
npm test                     # vitest
npm run build                # into internal/webui/dist, for go build -tags embed
```

CI (.github/workflows/ci.yml) runs the same commands, so passing them locally predicts CI. Images are built in CI only; there is no Docker in the dev container.

Branches: work goes on `dev`, which CI builds as the `edge` image. `main`, the default branch, holds the releases: it's fast-forwarded to a tested `dev` commit, never merged into, CI builds it as `rc`, and a `v*` tag on it makes the release. A fix to the candidate or a release goes on `main`, then `main` is merged into `dev`.

## Layout

- `cmd/detective`: the CLI, one file per subcommand.
- `internal/config`: YAML schema, defaults and validation.
- `internal/conn`: every outbound connection, built from Prometheus's `http_config`; direct or via Grafana's datasource proxy.
- `internal/source/*`: thin clients for Loki, the Prometheus API, Tempo, Grafana and Alertmanager.
- `internal/check`: step-by-step connection diagnostics and capability probing.
- `internal/inventory`: entity presets, label-to-entity mapping, discovery.
- `internal/query`: the polite query layer: concurrency caps and chunked ranges for PromQL, LogQL and TraceQL metrics, the pacing (`Pace`) and disk cache (`Cache`) of history replays, and `Load`, Detective's record of its own requests, which triage gets as evidence; replays rebuild it from Detective's own metrics (`LoadFromMetrics`).
- `internal/stats`: robust statistics (median, MAD, linear fits). Pure functions.
- `internal/detect`: the signal catalogue (`catalogue.yaml`), the engine and its detectors over metrics and log volume, and the log intake (templates, signatures).
- `internal/metricml`: learned models of metric series (Netdata's ML, written from its description): typing and transforms, features, k-means rings, the k-means and level bits, the rollup into `metricml` signals in two tiers (join-only, promoted to open candidates, capped a day), the live models on samples pushed by `remote_write`, saving where each series stands at a stop for the next start (`position.go`), the paced backfill of new series' history from the metrics store (`backfill.go`), and the replay over history. Experimental: `detective run` runs it with `metricml.enabled` (`internal/runner/metricml.go`); `detective metricml replay` replays it over history.
- `internal/logmine`: the Drain template miner, line preparation and the signature pack.
- `internal/alerts`: the alerts Alertmanager sends to the webhook (`POST /api/alertmanager`): parsed, held and kept in the store, ended when resolved, gone from Alertmanager's API or unheard too long, and made signals (detector `alert`) for correlation, with a daily cap beyond which they only join.
- `internal/traces`: new kinds of error in traces: one TraceQL metrics query each evaluation counts the error spans where failures start (`{ status = error } !<< { status = error }`) by service, span name and message; names and messages reduced to patterns (logmine's masks and your `mask_patterns`; a span name keeps its path but for the IDs and names in it); it goes on from how far it has read, whatever the evaluation's window; a pattern its service hasn't shown in `detect.traces.known_days` makes a `trace` signal, join-only until, with `detect.traces.open`, it lasts; the known patterns, open signals and cap are kept in the store (`internal/runner/traces.go`), as Tempo may keep traces for less.
- `internal/correlate`: grouping signals into candidates, with changes and recurrence.
- `internal/store`: PostgreSQL through pgx, with embedded migrations, and the lock that keeps one `detective run` per database; also the snapshots of baseline history and log rates a restart starts from (`detect.Snapshot`).
- `internal/finding`: findings, Grafana annotations and the Alertmanager notifier.
- `internal/suppress`: suppression rules, what each held back, and the rules noise feedback suggests.
- `internal/runner`: the live loop behind `detective run`, and its metrics.
- `internal/server`: `/healthz`, `/metrics`, `/api` and, with `server.web_ui`, the web UI on every other path, with optional TLS and auth.
- `internal/webapi`: `/api` over the store, shared by `run` and `serve`. Its golden files in `testdata` are real responses, which the web UI's tests load.
- `internal/webui`: serves the web UI's build, embedded with `-tags embed`; without the tag there's no UI and no need for Node.
- `web`: the web UI, a Vite project with React, TypeScript, Tailwind, React Router and TanStack Query.
- `docs`: `README.md`, the map; the quickstart; `technical/`, how each part works, running it, and the references (`configuration.md`, `metrics.md`). The repository's README is a front page that links into them. Tests in `internal/config` fail when the configuration reference misses a config key or a shipped signal, when the metrics reference misses a metric or a label, when a shipped alert rule uses a metric it doesn't describe, when a page that names the parts of something misses one (alert rules in `observability.md`, commands in `cli.md`, API routes in `api.md`, packages in `architecture.md` and this file, the Status page's problems in `web-ui.md`), and when a relative link in the markdown leads to no file or heading. `TestExternalLinks` checks the links to other sites, weekly in CI (`.github/workflows/links.yml`).
- `internal/inject`: the anomaly injector: a synthetic stack the evaluation scenarios run against in-process (with the learned models, fed history first, in the scenarios that ask for them), and a pusher of OTLP telemetry for `deploy/dev` and the CI integration tests.
- `internal/agent`: what the LLM does: template classification, evidence packs, triage with tools, the verifier. Prompts are versioned files in `prompts/`.
- `internal/redact`: secrets and personal data masked before anything reaches the LLM.
- `internal/llm`: the OpenAI-compatible client (pacing, retries) and the endpoint probe.
- `internal/report`: the item/section report the CLI prints.
- `internal/clock`: real and manual clocks.
- `internal/links`, `internal/promql`, `internal/memlimit`, `internal/version`: links into Grafana's Explore, narrowing a query to one series without a parser, the soft memory limit, the build's version.
- `internal/logging`: the log levels (TRACE to CRITICAL, with NOTICE), levels per component, and levels changed at runtime that revert.
- `internal/tracing`: spans of Detective's own work: the tracer, trace context in and out, attribute names. `otlp` sets the SDK up and exports OTLP/HTTP through `internal/conn`, without gRPC; `tracingtest` records spans in tests.
- `internal/tools/notices`: writes the third-party notices the binary and image carry: Go itself and the Go modules built in, in front of the web UI's packages that `web/scripts/notices.mjs` lists at `npm run build`.
- `internal/testutil`: a throwaway PKI, guarded HTTPS test servers and fake backends; `pgtest` gives each test a PostgreSQL database of its own.

## Conventions

- Generic product: no names, hosts, labels or tools from any particular deployment in code, docs, tests or examples. Use `example.com` hosts.
- Stdlib first. No AGPL dependencies, so no Loki or Tempo Go modules; their APIs get thin clients here.
- Every outbound HTTP connection goes through `internal/conn` so it gets `http_config` auth and TLS.
- Logic takes time from `internal/clock`, never `time.Now()`, so backtests can replay history. Measuring latency is the exception.
- Config decoding is strict (`KnownFields`). Custom `UnmarshalYAML` methods must use the `func(unmarshal func(any) error) error` signature; yaml.v3's `*yaml.Node` form drops strictness for nested fields.
- Tests run without network or Docker (but `TestExternalLinks`, which runs only with `DETECTIVE_TEST_EXTERNAL_LINKS` set): use `httptest` with the `internal/testutil` servers and fakes, or `internal/inject` for the detection pipeline. A test that needs the store gets a database from `pgtest` (its package's `TestMain` calls `pgtest.Main`): a throwaway cluster from the PostgreSQL binaries installed here, on a Unix socket, or the server `DETECTIVE_TEST_POSTGRES` names.
- Detection changes are checked against the scenarios (`internal/inject/scenarios_test.go`) and, before they're kept, a `detective backtest` over real history: count candidates per day and read them.
- Prompt and verifier changes are checked with `detective backtest -triage N` over real history: read the verdicts and what the verifier dropped. A changed prompt gets a new version (`TriagePrompt`, `ClassifyPrompt`); findings record it.
- Text sent to the LLM goes through `internal/redact` first, including tool results and entity names.
- Comments and user-facing text use British spelling.
- An API response change updates its golden file (`go test ./internal/webapi -update`), `web/src/api/types.ts` and the views that show it, in the same change.
- Finding text comes from the LLM, which read log lines: the UI renders it as text only, never as HTML or Markdown, and makes no links from it.
- Node's version in `web/.nvmrc` and the Dockerfile's Node image move together.
- Error and report text says what failed and what to change, in plain words.
- A unit of work gets a span with a short, stable name (`detect <signal>`, `execute_tool <name>`); evaluations, triages and classifications start new roots. Detective's attributes go under `detective.*`; the LLM's follow OpenTelemetry's GenAI conventions and requests the HTTP ones. Spans carry no secrets, and LLM messages only while `capture_llm_content` is on. Log calls on traced paths pass their context, so lines carry `trace_id`.
- A decision gets a counter: its labels name the outcome or reason from a fixed set of values, and no label takes values beyond what the configuration bounds (signals, scopes, entities in scopes). The core packages (`detect`, `correlate`, `agent`) report through observer interfaces or results, never importing Prometheus. Every metric has a row in `docs/technical/metrics.md`, with its labels' values and what a change in it means.
- Code logs through its component's logger (the `component` attribute), never `slog.Default` in a package. The levels mean: TRACE every step; DEBUG each unit of work; INFO what a person wants to know; NOTICE the significant normal events (starts and stops, findings that notify, notifications, people's actions); WARN a failure Detective carries on from; ERROR a function stopped working; CRITICAL Detective can't run. A message is a short, stable event name; details go in attributes. Never log secrets; raw log lines and LLM text only at TRACE. Guard TRACE and DEBUG on hot paths with `Enabled`.

## Documentation

A change updates the docs that describe it, in the same commit: what it changes for someone running Detective (a setting, a default, a metric, an alert rule, a command, a page, a limit, what it costs) and for someone reading how it works. Find them with the map below and by searching `docs/` for the names the change touches. The introduction (`docs/introduction/`), the quickstart and the README say the same things in plain words: check them too when what a newcomer sees, needs or pays changes. The tests in `internal/config` catch a missing name; prose that's become wrong, only reading catches.

| Code | Docs (under `docs/`) |
|---|---|
| `internal/config`, `deploy/detective.example.yaml` | `technical/configuration.md`: every key and its default |
| `internal/detect`, `internal/logmine`, `internal/stats` | `technical/detection.md`; the shipped signals and the detectors in `technical/configuration.md` |
| `internal/correlate` | `technical/correlation.md` |
| `internal/agent`, `internal/llm` | `technical/triage.md` (with what it costs), `technical/verification.md`, what's sent in `technical/redaction.md`, `probe` in `technical/cli.md` |
| `internal/redact` | `technical/redaction.md` |
| `internal/finding`, `internal/suppress` | `technical/notifications.md`, `technical/tuning.md` |
| `internal/metricml`, `internal/runner/metricml.go` | `technical/learned-models.md`; their memory in `technical/operations.md` |
| `internal/alerts`, `internal/runner/alerts.go` | `technical/alerts.md` |
| `internal/traces`, `internal/runner/traces.go` | `technical/detection.md`; `detect.traces` in `technical/configuration.md`; Tempo in `technical/compatibility.md` |
| `internal/runner` | `technical/architecture.md`, restarts in `technical/operations.md`, the Status page's problems in `technical/web-ui.md` |
| A metric, an alert rule (`deploy/prometheus`), the dashboard (`deploy/grafana`) | `technical/metrics.md`, `technical/observability.md` |
| `internal/logging`, `internal/tracing` | `technical/observability.md` |
| `internal/server`, `internal/webapi`, `web` | `technical/api.md`, `technical/web-ui.md`, the screenshots in `images/` |
| `internal/store` | `technical/operations.md` (the store, upgrading, backups), `technical/architecture.md` |
| `internal/check`, `internal/inventory`, `internal/conn`, `internal/source` | `technical/compatibility.md`, `quickstart.md` |
| `cmd/detective` | `technical/cli.md`; `backtest` and `eval` in `technical/tuning.md` |
| `.github/workflows`, `Dockerfile`, `deploy/dev` | `technical/development.md`, the image in `technical/operations.md`, what CI tests in `technical/compatibility.md` |
| `deploy/kubernetes` | Kubernetes in `technical/operations.md`; a shipped alert rule's change is copied into its PrometheusRule (`TestKubernetesManifests` checks) |
| A new package | `technical/architecture.md` and this file's layout |
