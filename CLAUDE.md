# Detective

A Go service that finds anomalies in LGTM stacks: deterministic detectors produce signals, an LLM triages them, code verifies the result. See README.md for the commands.

## Commands

```sh
go build ./...
go test -race -shuffle=on ./...
golangci-lint run            # v2; config in .golangci.yml
golangci-lint fmt            # gofumpt + goimports
go tool govulncheck ./...
go tool actionlint           # after editing .github/workflows
```

CI (.github/workflows/ci.yml) runs the same commands, so passing them locally predicts CI. Images are built in CI only; there is no Docker in the dev container.

## Layout

- `cmd/detective`: the CLI, one file per subcommand.
- `internal/config`: YAML schema, defaults and validation.
- `internal/conn`: every outbound connection, built from Prometheus's `http_config`; direct or via Grafana's datasource proxy.
- `internal/source/*`: thin clients for Loki, the Prometheus API, Tempo, Grafana and Alertmanager.
- `internal/check`: step-by-step connection diagnostics and capability probing.
- `internal/inventory`: entity presets, label-to-entity mapping, discovery.
- `internal/query`: the polite query layer: concurrency caps and chunked ranges for PromQL and LogQL.
- `internal/stats`: robust statistics (median, MAD, linear fits). Pure functions.
- `internal/detect`: the signal catalogue (`catalogue.yaml`), the engine and its detectors over metrics and log volume, and the log intake (templates, signatures).
- `internal/logmine`: the Drain template miner, line preparation and the signature pack.
- `internal/correlate`: grouping signals into candidates, with changes and recurrence.
- `internal/store`: SQLite (CGO-free) with embedded migrations.
- `internal/finding`: findings, Grafana annotations and the Alertmanager notifier.
- `internal/runner`: the live loop behind `detective run`, and its metrics.
- `internal/server`: `/healthz`, `/metrics`, `/status` and `/api`, with optional TLS and auth.
- `internal/inject`: the anomaly injector: a synthetic stack the evaluation scenarios run against in-process, and a pusher of OTLP telemetry for `deploy/dev` and the CI integration tests.
- `internal/agent`: what the LLM does: template classification, evidence packs, triage with tools, the verifier. Prompts are versioned files in `prompts/`.
- `internal/redact`: secrets and personal data masked before anything reaches the LLM.
- `internal/llm`: the OpenAI-compatible client (pacing, retries) and the endpoint probe.
- `internal/report`: the item/section report the CLI prints.
- `internal/clock`: real and manual clocks.
- `internal/testutil`: a throwaway PKI, guarded HTTPS test servers and fake backends.

## Conventions

- Generic product: no names, hosts, labels or tools from any particular deployment in code, docs, tests or examples. Use `example.com` hosts.
- Stdlib first. No AGPL dependencies, so no Loki or Tempo Go modules; their APIs get thin clients here.
- Every outbound HTTP connection goes through `internal/conn` so it gets `http_config` auth and TLS.
- Logic takes time from `internal/clock`, never `time.Now()`, so backtests can replay history. Measuring latency is the exception.
- Config decoding is strict (`KnownFields`). Custom `UnmarshalYAML` methods must use the `func(unmarshal func(any) error) error` signature; yaml.v3's `*yaml.Node` form drops strictness for nested fields.
- Tests run without network or Docker: use `httptest` with the `internal/testutil` servers and fakes, or `internal/inject` for the detection pipeline.
- Detection changes are checked against the scenarios (`internal/inject/scenarios_test.go`) and, before they're kept, a `detective backtest` over real history: count candidates per day and read them.
- Prompt and verifier changes are checked with `detective backtest -triage N` over real history: read the verdicts and what the verifier dropped. A changed prompt gets a new version (`TriagePrompt`, `ClassifyPrompt`); findings record it.
- Text sent to the LLM goes through `internal/redact` first, including tool results and entity names.
- Comments and user-facing text use British spelling.
- Error and report text says what failed and what to change, in plain words.
