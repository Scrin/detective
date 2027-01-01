# Compatibility

What Detective reads and writes, which of it is optional, and what CI tests against. `detective check` tries every
configured connection and probes the optional features, so it's the quickest way to see what works with your stack.
It also reports Loki's patterns, which Detective doesn't use but which tell you what the stack offers, and Tempo's
TraceQL metrics, which the trace detector needs.

Only the metrics store and PostgreSQL are required. Each of the others adds something: Loki the log signals, Tempo the
trace signals and trace tools, Grafana annotations and links, Alertmanager notifications, the LLM triage.

| Part | What Detective needs | Optional |
|---|---|---|
| **Metrics store** | Prometheus's [HTTP query API](https://prometheus.io/docs/prometheus/latest/querying/api/): Prometheus or Mimir, directly or through Grafana's datasource proxy, with about two weeks of history (`detect.baseline_days`) | [Span metrics](https://grafana.com/docs/tempo/latest/metrics-from-traces/span-metrics/span-metrics-metrics-generator/), for the request and error signals of traced services |
| **Store** | PostgreSQL 15 or newer, a database of Detective's own | |
| **LLM** | An OpenAI-compatible [chat completions](https://developers.openai.com/api/reference/resources/chat) endpoint | The whole of it: without one, Detective detects without judging. Native tool calling and structured answers (`llm.features`; `detective probe` tells which the endpoint has) |
| **Loki** | The [query API](https://grafana.com/docs/loki/latest/reference/loki-http-api/), for the log scopes you list and triage's log tools | |
| **Tempo** | The [search and trace APIs](https://grafana.com/docs/tempo/latest/api_docs/), for triage's trace tools | [TraceQL metrics](https://grafana.com/docs/tempo/latest/metrics-from-traces/metrics-queries/) with negated structural operators (`!<<`), for the [trace detector](detection.md#traces); without the operators, for [what failed](triage.md#the-evidence-pack) behind a signal over span metrics, with event attributes for why; tested with Tempo 3.1 |
| **Grafana** | The [HTTP API](https://grafana.com/docs/grafana/latest/developer-resources/api-reference/http-api/api-legacy/), for annotations, datasources and links into Explore | Annotations (a token that can write them); the datasource proxy |
| **Alertmanager** | The [v2 API](https://github.com/prometheus/alertmanager/blob/main/api/v2/openapi.yaml), to send findings and to read the alerts firing | |
| **Learned models** (experimental) | Prometheus's [`remote_write` 1.0](https://prometheus.io/docs/specs/prw/remote_write_spec/) (snappy-compressed protobuf) | |

Every connection takes Prometheus's `http_config`: Basic auth, Bearer tokens, mTLS, headers and proxies
([configuration](configuration.md#sources)).

**Entities:** the presets cover Kubernetes, Docker Compose and plain Prometheus labels
([`entities`](configuration.md#entities)); `detective discover` suggests a configuration from what's in your stack.

**Running it:** with Docker Compose ([quickstart](../quickstart.md)) or on Kubernetes, from the manifests in
`deploy/kubernetes` ([Operations](operations.md#kubernetes)). The manifests are checked by a test against the image
and the configuration, not on a cluster in CI.

**What CI tests:** every commit runs the unit tests against PostgreSQL 15 and 18, and integration tests against
[`grafana/otel-lgtm`](https://github.com/grafana/docker-otel-lgtm) (Grafana, Loki, Prometheus and Tempo in one
container), fed by `detective inject`'s synthetic shop,
where the injected faults must be found. The image is built for amd64 and arm64.

**What's been run:** besides CI's Prometheus, Detective runs daily against Mimir, and with hosted open-weight models
(Qwen and GLM) behind OpenAI-compatible APIs. Other metrics stores with Prometheus's query API, such as Thanos or
Cortex, and other OpenAI-compatible LLM servers, may work; they haven't been run.
