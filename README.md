# Detective

Detective watches an LGTM stack (Loki, Grafana, Tempo, Mimir) and reports the few anomalies that matter, each backed by checked evidence. Cheap statistical detectors find the clues, an LLM judges them, and code verifies the LLM's claims before anything is notified through Alertmanager or Grafana annotations.

It is self-hosted: one static binary in a slim multi-arch image, one YAML file, and any OpenAI-compatible LLM endpoint.

> **Status:** early development. Detection and LLM triage work: metric, log and change detectors over seasonal baselines, correlated into candidates; log templates classified by the LLM; each candidate triaged with an evidence pack and read-only tools, verified, stored and shown as a Grafana annotation. Alertmanager notifications are built and off by default (shadow mode) while findings are reviewed.

## Commands

| Command | What it does |
|---|---|
| `detective run` | Watches the stack: evaluates every detector each minute, groups related signals into candidates with the changes before them, stores them and shows them as Grafana annotations. Serves `/healthz`, `/metrics` and `/status`. |
| `detective backtest` | Runs the same detectors over history (`-from`, `-to`) and reports the candidates they would have raised, per day. `-triage N` also triages N of them with the LLM, each as it looked when it opened. Use it to tune before running live. |
| `detective investigate` | Asks the LLM what happened to something over a time window, such as `-entity host=web1 -from "2026-11-05 14:00" "why was it slow?"`. It starts from what Detective stored and uses the same read-only tools as triage. |
| `detective findings` | Lists recent findings: verdict, severity, whether they were notified, and their feedback. `-show ID` prints one in full, with the evidence the LLM saw and what the verifier dropped. |
| `detective feedback` | Records a finding as `useful`, `noise` or `wrong-cause`, with an optional note. Tagging its Grafana annotation `detective:useful` (and so on) does the same. |
| `detective check` | Connects to every configured backend and reports each step: DNS, TCP, TLS, client certificate, authentication, API path. Then probes optional features (Loki patterns, span metrics, TraceQL metrics), history depth, scrape interval, Grafana datasources and permissions, and which Alertmanager receiver each severity would reach. Exits non-zero on any failure. |
| `detective discover` | Lists the entities in Loki, the metrics store and Tempo, suggests an `entities` configuration, and flags entities labelled differently across sources. |
| `detective probe` | Tests the LLM endpoint: plain answers, thinking and how to turn it off, `response_format`, and native tool calling. Suggests `llm.features`. `-burst N` measures the real rate limit. |
| `detective healthcheck` | Asks a running Detective whether it's healthy; the image's `HEALTHCHECK` uses it, as there's no curl. |
| `detective inject` | Pushes a synthetic shop's logs, metrics and traces, with faults, to an OTLP endpoint: for demos and integration tests. |
| `detective version` | Prints the version. |

Every command takes `-config` (default `detective.yaml`); `-h` lists the rest.

## Configuration

Start from [`deploy/detective.example.yaml`](deploy/detective.example.yaml). Custom signals write `<by>` and `<window>` for the entity labels and the rate window, which Ansible and Helm leave alone when they template the file; the older `{{by}}` and `{{window}}` still work where the config isn't a template. Every outbound connection takes Prometheus's [`http_config`](https://prometheus.io/docs/prometheus/latest/configuration/configuration/#http_config) block, so mTLS, Basic auth, Bearer tokens, OAuth2, custom headers and proxies work as they do in scrape and remote-write configs, in any combination. Secrets come from files, which are re-read, so rotation needs no restart.

## How detection works

- **Metrics:** a shipped catalogue of PromQL (node_exporter, cAdvisor, kubelet, kube-state-metrics, span metrics, the telemetry pipeline's own metrics) feeds six detectors: deviation from the usual range at this time of day, level shifts, forecasts of disks, memory and volumes filling, absence, crash loops and pipeline health, including remote-write lag. Baselines come from the metrics store's own history, so there's no learning period.
- **Logs**, for the scopes you list: volume per entity through the same detectors; a template miner (Drain) that flags error messages never seen before and error templates far above their usual rate; and curated signatures such as a full disk, I/O errors and the OOM killer.
- **Changes:** restarts, version and image changes, configuration reloads and Grafana annotations are attached to the candidates that follow them.
- **Candidates** group signals on the same workload, host or group, and say when the same thing happened at this time on earlier days.
- **Triage:** the LLM gets an evidence pack that code builds and redacts: the signals and their series, log examples, changes, recurrence, alerts, neighbouring problems and earlier findings with their feedback. It may make a few read-only queries (PromQL, a scope's logs as templates, traces, alerts), then gives a verdict: `anomaly`, `expected` or `inconclusive`, with severity, causes citing the evidence, and next checks.
- **Verification:** code checks the verdict before it goes anywhere. Causes must cite real evidence, quote it verbatim and get its numbers right, or they're dropped. `critical` needs deterministic evidence, such as a full disk; the LLM's judgement alone stops at `warning`. Low-confidence findings are stored, not notified.
- **Redaction:** secrets are always masked. IPs, emails and patterns of your own (`mask_patterns`) are replaced with stable placeholders before anything reaches the LLM.

## Running

```sh
docker run -d --name detective \
  -v "$PWD/detective.yaml:/etc/detective/detective.yaml:ro" \
  -v "$PWD/secrets:/run/secrets:ro" \
  -v detective-data:/data \
  -p 8080:8080 \
  ghcr.io/scrin/detective:edge
```

The image runs `detective run` by default. Run `detective check` first to see that every connection works.

Scrape `/metrics` and load [`deploy/prometheus/detective-rules.yaml`](deploy/prometheus/detective-rules.yaml): it alerts when Detective stops evaluating, its LLM requests all fail, triage falls behind or its queries fail. [`deploy/grafana/detective.json`](deploy/grafana/detective.json) is a dashboard of the same metrics: what's detected and triaged, LLM use and cost, the logs read and Detective's own health. It needs only the metrics store.

The image runs as UID 65532 with no shell, on amd64 and arm64. Secret files must be readable by that UID; for files only you can read, such as a `0600` key, add `--user "$(id -u):$(id -g)"` and give `/data` a directory that user can write.

## Development

Go 1.27. No Docker needed for tests: the connection tests run in-process TLS servers that demand mTLS, Basic and Bearer auth, and the detection scenarios run against an in-process synthetic stack.

For a stack to look at, [`deploy/dev/compose.yaml`](deploy/dev/compose.yaml) runs `grafana/otel-lgtm`, `detective inject` pushing a synthetic shop's logs, metrics and traces with a fault every half hour, and Detective watching it. CI runs the same pieces as integration tests: the injector's faults must be found through real Loki queries.

```sh
go test -race -shuffle=on ./...
golangci-lint run
golangci-lint fmt
go tool govulncheck ./...
go tool actionlint
```
