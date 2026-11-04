# Detective

Detective watches an LGTM stack (Loki, Grafana, Tempo, Mimir) and reports the few anomalies that matter, each backed by checked evidence. Cheap statistical detectors find the clues, an LLM judges them, and code verifies the LLM's claims before anything is notified through Alertmanager or Grafana annotations.

It is self-hosted: one static binary in a slim multi-arch image, one YAML file, and any OpenAI-compatible LLM endpoint.

> **Status:** early development. The foundations work today: connecting to every backend with whatever authentication it needs, diagnosing connection problems, discovering entities, and probing the LLM endpoint. Detection and triage come next.

## Commands

| Command | What it does |
|---|---|
| `detective check` | Connects to every configured backend and reports each step: DNS, TCP, TLS, client certificate, authentication, API path. Then probes optional features (Loki patterns, span metrics, TraceQL metrics), history depth, scrape interval, Grafana datasources and permissions, and which Alertmanager receiver each severity would reach. Exits non-zero on any failure. |
| `detective discover` | Lists the entities in Loki, the metrics store and Tempo, suggests an `entities` configuration, and flags entities labelled differently across sources. |
| `detective probe` | Tests the LLM endpoint: plain answers, thinking and how to turn it off, `response_format`, and native tool calling. Suggests `llm.features`. `-burst N` measures the real rate limit. |
| `detective version` | Prints the version. |

Every command takes `-config` (default `detective.yaml`); `-h` lists the rest.

## Configuration

Start from [`deploy/detective.example.yaml`](deploy/detective.example.yaml). Every outbound connection takes Prometheus's [`http_config`](https://prometheus.io/docs/prometheus/latest/configuration/configuration/#http_config) block, so mTLS, Basic auth, Bearer tokens, OAuth2, custom headers and proxies work as they do in scrape and remote-write configs, in any combination. Secrets come from files, which are re-read, so rotation needs no restart.

## Running

```sh
docker run --rm \
  -v "$PWD/detective.yaml:/etc/detective/detective.yaml:ro" \
  -v "$PWD/secrets:/run/secrets:ro" \
  ghcr.io/scrin/detective:edge check
```

The image runs as UID 65532 with no shell, on amd64 and arm64. Secret files must be readable by that UID; for files only you can read, such as a `0600` key, add `--user "$(id -u):$(id -g)"`.

## Development

Go 1.27. No Docker needed for tests: the connection tests run in-process TLS servers that demand mTLS, Basic and Bearer auth.

```sh
go test -race -shuffle=on ./...
golangci-lint run
golangci-lint fmt
go tool govulncheck ./...
go tool actionlint
```
