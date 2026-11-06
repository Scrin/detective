# Detective

Detective watches an LGTM stack (Loki, Grafana, Tempo, Mimir) and reports the few anomalies that matter, each backed by checked evidence. Cheap statistical detectors find the clues, an LLM judges them, and code verifies the LLM's claims before anything is notified through Alertmanager or Grafana annotations.

It is self-hosted: one static binary in a slim multi-arch image, one YAML file, and any OpenAI-compatible LLM endpoint.

> **Status:** early development. Detection and LLM triage work: metric, log and change detectors over seasonal baselines, correlated into candidates; log templates classified by the LLM; each candidate triaged with an evidence pack and read-only tools, verified, stored and shown as a Grafana annotation and in an optional web UI, where people review them. Alertmanager notifications are built and off by default (shadow mode) while findings are reviewed.

## Commands

| Command | What it does |
|---|---|
| `detective run` | Watches the stack: evaluates every detector each minute, groups related signals into candidates with the changes before them, stores them and shows them as Grafana annotations. Serves `/healthz`, `/metrics`, the API at `/api`, and the [web UI](#web-ui) when it's turned on. |
| `detective backtest` | Runs the same detectors over history (`-from`, `-to`) and reports the candidates they would have raised, per day. `-triage N` also triages N of them with the LLM, each as it looked when it opened. Use it to tune before running live. |
| `detective investigate` | Asks the LLM what happened to something over a time window, such as `-entity host=web1 -from "2026-11-05 14:00" "why was it slow?"`. It starts from what Detective stored and uses the same read-only tools as triage. |
| `detective findings` | Lists recent findings: verdict, severity, whether they were notified, and their feedback. `-show ID` prints one in full, with the evidence the LLM saw and what the verifier dropped. |
| `detective feedback` | Records a finding as `useful`, `noise` or `wrong-cause`, with an optional note. The web UI does the same. |
| `detective serve` | Serves the API and, with `-web-ui`, the web UI over a store, without watching anything: for browsing a copy of a store, and for developing the UI. |
| `detective check` | Connects to every configured backend and reports each step: DNS, TCP, TLS, client certificate, authentication, API path. Then probes optional features (Loki patterns, span metrics, TraceQL metrics), history depth, scrape interval, Grafana datasources and permissions, and which Alertmanager receiver each severity would reach. Exits non-zero on any failure. |
| `detective discover` | Lists the entities in Loki, the metrics store and Tempo, suggests an `entities` configuration, and flags entities labelled differently across sources. |
| `detective probe` | Tests the LLM endpoint: plain answers, thinking and how to turn it off, `response_format`, and native tool calling. Suggests `llm.features`. `-burst N` measures the real rate limit. |
| `detective healthcheck` | Asks a running Detective whether it's healthy; the image's `HEALTHCHECK` uses it, as there's no curl. |
| `detective inject` | Pushes a synthetic shop's logs, metrics and traces, with faults, to an OTLP endpoint: for demos and integration tests. |
| `detective version` | Prints the version. |

Every command takes `-config` (default `detective.yaml`) and `-log-level`; `-h` lists the rest.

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

## Logging

`run` and `serve` log JSON lines to stdout (or text, with `log.format: text`); the other commands log text to stderr, at WARN unless `-log-level` says otherwise. Each line has a `level`, a short, stable `msg` naming the event, and the `component` that logged it, with the details in attributes.

| Level | What gets logged | Lines on a small stack¹ |
|---|---|---|
| TRACE | Every step: each query, each series' evaluation, the LLM's requests and answers (redacted, as sent), the raw lines behind signature matches | about 140,000 an hour from detection alone |
| DEBUG | Each unit of work: every evaluation, each scope's log read, near misses a detector held back, LLM requests and tool calls, annotation writes, API requests | about 350 an hour, plus one per API request while the web UI is open |
| INFO | What a person wants to know: signals and candidates opening and closing, findings, the configuration at start, an hourly summary | 150–250 a day, NOTICE included |
| NOTICE | The significant normal events: starts and stops, findings that notify or would, notifications sent or held back, feedback and log level changes (with `via`: the web UI or the API) | a few a day |
| WARN | A failure Detective carries on from or retries: a query, one signal's evaluation, a triage attempt, a notification | |
| ERROR | A function stopped working: triage given up for a candidate, annotations turned off by a refused credential | |
| CRITICAL | Detective can't start, or stops because of a failure | |

¹ 31 signals, four log scopes and about 600,000 log lines an hour, measured with `backtest` and `run`.

```yaml
log:
  level: info              # trace, debug, info, notice, warn, error or critical
  components: { llm: debug } # a level for single components
  summary_every: 1h        # 0 turns the summary off
```

The components are `runner`, `detect`, `intake`, `correlate`, `triage`, `classify`, `llm`, `query`, `notify`, `annotate`, `server` and `store`. `-log-level` overrides `log.level`.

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

## Web UI

Detective can serve a web UI for reviewing findings: a list of what's new, each finding with its verdict, the evidence its causes cite, what the verifier changed, the signals and the model's tool calls, and buttons for feedback. Keyboard shortcuts cover the whole review.

It's off by default. `server.web_ui: true` turns it on, at the root of Detective's address: `/metrics` stays the metrics, `/api/` the API, `/healthz` the health check, and every other path is the UI. Serve it at the root of its own host, such as `https://detective.example.com/`; a path prefix isn't supported. A reverse proxy needs no special configuration for it: pass everything to Detective.

**Authentication.** The UI has no users, sessions or login of its own: it uses the same `server.auth` and client certificates as the API. Anyone who reaches it can read findings, including the redacted evidence and the LLM's transcripts, and give feedback. Like Loki and Mimir, Detective expects you to put it behind authentication you choose when it's reachable beyond a trusted network.

| `server` setting | The web UI |
|---|---|
| No `auth` | Open to anyone who reaches it. Fine on a trusted network; otherwise, put an authenticating reverse proxy in front |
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

Go 1.27. No Docker needed for tests: the connection tests run in-process TLS servers that demand mTLS, Basic and Bearer auth, and the detection scenarios run against an in-process synthetic stack.

For a stack to look at, [`deploy/dev/compose.yaml`](deploy/dev/compose.yaml) runs `grafana/otel-lgtm`, `detective inject` pushing a synthetic shop's logs, metrics and traces with a fault every half hour, and Detective watching it. CI runs the same pieces as integration tests: the injector's faults must be found through real Loki queries.

```sh
go test -race -shuffle=on ./...
golangci-lint run
golangci-lint fmt
go tool govulncheck ./...
go tool actionlint
```

The web UI is a Vite, React, TypeScript and Tailwind project in [`web/`](web/), built to static files that `go build -tags embed` puts into the binary; the image always has it. A plain `go build` has no UI and needs no Node. To work on the UI, run the API over a store and Vite's dev server, which proxies `/api` to it and reloads as you edit:

```sh
go run ./cmd/detective serve -data /path/to/data   # the API on server.listen, by default :8080
cd web && npm ci && npm run dev                     # the UI at http://localhost:5173

npm run check                  # eslint, prettier, tsc
npm test                       # vitest, against the API's golden responses in internal/webapi/testdata
npm run build                  # into internal/webui/dist
go build -tags embed ./cmd/detective
```
