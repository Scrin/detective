# Configuration reference

Detective reads one YAML file: `detective.yaml` in the working directory, or the file `-config` names. In the image
it's `/etc/detective/detective.yaml`. Only `store.url` and `sources.prometheus` are required to run; the
[quickstart](../quickstart.md) starts from a minimal configuration, and
[`deploy/detective.example.yaml`](../../deploy/detective.example.yaml) shows the common sections with comments. This
page describes every key.

- **Strict:** an unknown key is an error, and so is a value out of range. The error names the key and says what's
  wrong. `detective check` reads the file as `run` does, and then tries every connection.
- **Paths:** file paths, such as secrets and certificates, are relative to the configuration file's directory.
- **Durations** are written as Prometheus writes them: `30s`, `5m`, `1h`, `1d`.
- **Secrets** come from files, never from the file itself. They're read again when they change, so rotating one
  needs no restart.
- **`http_config`:** every outbound connection takes Prometheus's
  [`http_config`](https://prometheus.io/docs/prometheus/latest/configuration/configuration/#http_config) block:
  `basic_auth`, `authorization`, `oauth2`, `tls_config` (client certificates and CAs), `http_headers`, `proxy_url`
  and the rest, in any combination. Without one, a connection has no credentials and verifies TLS against the
  system's CAs. A credential sent over plain `http://` to a host that may be beyond your network (anything but a
  loopback or private address, or a name without dots, such as a Compose service's) gets a warning from
  `detective check` and a WARN when `run` starts. Every request names itself with the User-Agent
  `detective/<version> <command>`, such as `detective/v1.2.3 backtest`, so the backends' logs tell a backtest's
  reads from the live loop's.

Everything but `store.url` and `sources.prometheus` adds something, and the defaults are what this page lists.

## Top level

| Key | Default | What it does |
|---|---|---|
| `timezone` | `UTC` | Where the environment's schedules run, as an [IANA name](https://en.wikipedia.org/wiki/List_of_tz_database_time_zones) such as `Europe/London`. Baselines compare each moment with the same time of day on earlier days in this zone. |
| `system_card` | none | A Markdown or text file about the environment that triage reads: services and what depends on what, schedules such as backups, known noise, what matters most. Redacted like everything else the LLM sees. |

## `store`

The PostgreSQL database, 15 or newer, that Detective keeps its state in: give it a database and a role of its own.
[Operations](operations.md#the-store) says how Detective uses it.

| Key | Default | What it does |
|---|---|---|
| `store.url` | none | The database, as a [libpq URL](https://www.postgresql.org/docs/current/libpq-connect.html#LIBPQ-CONNSTRING) (`postgres://detective@db.example.com:5432/detective?sslmode=verify-full`) or key=value string, with TLS in it (`sslmode`, `sslrootcert`, `sslcert`, `sslkey`); the [`PG*` environment variables](https://www.postgresql.org/docs/current/libpq-envars.html) fill in the rest. Required by `run`, `serve`, `findings`, `feedback` and `eval`. |
| `store.password_file` | none | A file holding the password, read for each new connection, so rotating it needs no restart. Better than a password in the URL, which ends up wherever the config does. |
| `store.max_connections` | `8` | The most connections the store opens at once, from 1 to 100. The runner holds one more, for its lock. |

## `server`

Detective's own HTTP server: `/healthz` (always open), `/metrics`, the API under `/api/` and, with `web_ui`, the
web UI on every other path. [The web UI](web-ui.md) says how to serve and protect it, and the [API](api.md) what's on
it.

| Key | Default | What it does |
|---|---|---|
| `server.listen` | `:8080` | Address to listen on, as `host:port`. |
| `server.tls.cert_file` | none | Serve HTTPS with this certificate. Both files are read again when they change. |
| `server.tls.key_file` | none | The certificate's key. Required with `cert_file`. |
| `server.tls.client_ca_file` | none | Also require client certificates signed by this CA, except on `/healthz`. |
| `server.auth.basic_auth.username` | none | Require Basic auth with this user on `/api`, the web UI and, unless `metrics_auth` is false, `/metrics`. |
| `server.auth.basic_auth.password_file` | none | The file holding the password. Required with `username`. |
| `server.auth.bearer_token_file` | none | Require this Bearer token instead of Basic auth. Browsers can't send one, so the web UI then needs a reverse proxy that adds it. |
| `server.push_auth.basic_auth.username` | none | A credential that can only push: `POST /api/v1/write` takes it besides `auth`'s, and every other path refuses it, so the Prometheus servers that push to the learned models needn't hold `auth`'s. Without `auth`, pushes need it and the rest stays as open as before. Needs `metricml.enabled` ([who may push](learned-models.md#push)). |
| `server.push_auth.basic_auth.password_file` | none | The file holding the password. Required with `username`. |
| `server.push_auth.bearer_token_file` | none | Require this Bearer token for pushes instead of Basic auth. |
| `server.alerts_auth.basic_auth.username` | none | A credential that can only send alerts: `POST /api/alertmanager`, Alertmanager's webhook, takes it besides `auth`'s, and every other path refuses it, so Alertmanager needn't hold `auth`'s. Without `auth`, the webhook needs it and the rest stays as open as before. Needs `alerts.enabled` ([security](alerts.md#security)). |
| `server.alerts_auth.basic_auth.password_file` | none | The file holding the password. Required with `username`. |
| `server.alerts_auth.bearer_token_file` | none | Require this Bearer token for alerts instead of Basic auth. |
| `server.metrics_auth` | `true` with `auth` | `false` leaves `/metrics` open for scraping while the rest needs the credential. |
| `server.web_ui` | `false` | Serve the web UI. It has no login of its own: it's protected as the API is. See [the web UI's authentication](web-ui.md#authentication). |
| `server.external_url` | none | Where people reach the web UI, such as `https://detective.example.com`, for links to findings in alerts and Grafana annotations. Needs `web_ui`, and no path: the UI is served at the root of its host. |
| `server.allowed_hosts` | none | Without `auth`, more names Detective answers to, besides IP addresses, names without a dot or under `.localhost`, `.local`, `.internal`, `.home.arpa`, `.lan` and `.svc`, and `external_url`'s and `listen`'s host ([why](web-ui.md#authentication)). `*` answers every name. |

## `log`

| Key | Default | What it does |
|---|---|---|
| `log.level` | `info` | `trace`, `debug`, `info`, `notice`, `warn`, `error` or `critical`. [Logging](observability.md#logging) says what each level logs. `-log-level` overrides it. |
| `log.format` | `json` | `json` or `text`, for `run` and `serve`. The other commands write text to stderr. |
| `log.components` | none | Levels for single components, such as `{ llm: debug, query: trace }`, over `level`. |
| `log.summary_every` | `1h` | How often an INFO line sums up what happened in the period. `0` turns it off. |

## `tracing`

Detective's own traces, sent as OTLP over HTTP. Without this section, tracing is off, unless the standard `OTEL_*`
variables turn it on. [Tracing](observability.md#tracing) describes the spans.

| Key | Default | What it does |
|---|---|---|
| `tracing.endpoint` | required | The OTLP/HTTP base URL, such as `https://otlp.example.com`. `/v1/traces` is appended unless it's there. |
| `tracing.http_config` | none | Credentials and TLS for the endpoint. |
| `tracing.timeout` | `10s` | How long one export may take. |
| `tracing.resource_attributes` | none | Attributes describing this Detective, such as `host.name` and `deployment.environment.name`. `service.name`, `service.version` and `service.instance.id` are set unless given here. |
| `tracing.sampling` | `1` | The share, from 0 to 1, of the traces Detective starts itself that are kept. A caller's decision, such as a reverse proxy's, is followed. |
| `tracing.evaluation_sampling` | `1` | The share of the every-interval evaluation traces that are kept: most of the spans. |
| `tracing.propagate` | `true` | Send W3C trace context with every request, so the backends' own spans join Detective's traces. |
| `tracing.capture_llm_content` | `false` | Record the messages sent to the LLM, redacted as they were sent, and its replies, on the spans. Anyone who can read the traces can then read the evidence. |

## `sources`

The backends Detective reads. Each of Loki, the metrics store and Tempo is reached either directly at its `url`, or
through Grafana's datasource proxy with `grafana_datasource_uid` and Grafana's credential.

| Key | Default | What it does |
|---|---|---|
| `sources.<backend>.url` | — | The backend's base URL, where `<backend>` is `loki`, `prometheus` or `tempo`. For the metrics store, the base of its Prometheus API, as Grafana's datasource has it (such as `https://metrics.example.com/prometheus` for Mimir). |
| `sources.<backend>.grafana_datasource_uid` | — | Reach the backend through this Grafana datasource instead of `url`. Needs `sources.grafana`. |
| `sources.<backend>.http_config` | none | Credentials and TLS for the backend. Ignored through Grafana, which uses its own. Multi-tenant backends take their tenant header here: `http_headers: { X-Scope-OrgID: { values: [tenant-1] } }`. |
| `sources.<backend>.timeout` | `30s` | How long one request may take. |

- **`sources.prometheus`** is the one required source: metrics, with history for the baselines. Use the long-term
  store, not a Prometheus that keeps a few hours.
- **`sources.loki`** is needed for `scopes` and for custom signals in LogQL.
- **`sources.tempo`** gives triage traces to read. Span metrics, if you have them, come from the metrics store.

### `sources.grafana`

Grafana gives Detective datasource lookups, annotations (read as changes, and written for candidates), links into
Explore and, optionally, a way to reach the other backends.

| Key | Default | What it does |
|---|---|---|
| `sources.grafana.url` | required | Where Detective reaches Grafana's API. |
| `sources.grafana.org_id` | `1` | The org Detective works in: its datasources and annotations. |
| `sources.grafana.http_config` | none | A Viewer credential, such as `authorization: { credentials_file: … }` with a service account token. |
| `sources.grafana.annotations_http_config` | `http_config` | The credential that writes annotations: an Editor token in Grafana OSS, of a service account of its own ([why](notifications.md#grafana-annotations)). Without it, `http_config` is used, which then needs the Editor role. |
| `sources.grafana.datasource_uids` | none | The Grafana datasource of a source (`loki`, `prometheus`, `tempo`), for links. Only needed where Grafana reaches a backend at another URL than Detective does. |
| `sources.grafana.links.url` | `url` | Where people's browsers reach Grafana, when that isn't `url`. |
| `sources.grafana.links.org_id` | `org_id` | The org links open in. |
| `sources.grafana.links.datasource_uids` | none | Each source's datasource in that org. Links into another org than the API's need them, as its token can't see that org's datasources. |
| `sources.grafana.timeout` | `30s` | How long one request may take. |

## `alertmanagers`

Every member of the Alertmanager cluster: findings go to each, as Prometheus sends alerts. Triage also reads the
first one that answers for the alerts and silences on a candidate's entities.

| Key | Default | What it does |
|---|---|---|
| `alertmanagers[].url` | required | The Alertmanager's base URL, with its route prefix or a proxy's path prefix, such as `https://am.example.com/alertmanager/`. |
| `alertmanagers[].http_config` | none | Credentials and TLS. |
| `alertmanagers[].timeout` | `30s` | How long one request may take. |

## `entities`

How series, log streams and traces map onto entities: a **scope** (a host or cluster), a **group** (a project,
namespace or job) and a **workload** (a container, unit or service). Detective groups signals into candidates by
entity, and links changes to the candidates on the same entity. `detective discover` suggests a configuration.

| Key | Default | What it does |
|---|---|---|
| `entities.preset` | `prometheus` | The label lists to start from: `kubernetes`, `compose` or `prometheus`. |
| `entities.levels` | the preset's | Label lists, as `{ scope: […], group: […], workload: […] }`, that replace the preset's for every source. A level left out keeps the preset's. The first label present on a series wins. |
| `entities.sources` | none | Label lists for one source (`loki`, `metrics`, `traces` or `alerts`), over `levels`, such as `{ loki: { workload: [container_name, unit, filename] } }`. `alerts`, for [the alerts Alertmanager sends](alerts.md), is by default the `metrics` source's lists, then the `loki` source's labels they lack. |
| `entities.partition_labels` | none | Labels that tell replicas or zones apart, such as an HA pair's: kept on the evidence, but they don't split one entity into several. When hosts boot together, triage is told which of these they share. |

The presets:

| Preset | Scope | Group | Workload | Traces (scope, group, workload) |
|---|---|---|---|---|
| `kubernetes` | `cluster` | `namespace` | `container`, `pod`, `service_name` | `k8s.cluster.name`; `k8s.namespace.name`, `service.namespace`; `service.name` |
| `compose` | `host` | `compose_project`, `job` | `container_name`, `compose_service`, `unit`, `syslog_identifier`, `app_name`, `service_name`, `filename` | `host.name`; `service.namespace`; `service.name` |
| `prometheus` | `cluster` | `job` | `instance` | none; `service.namespace`; `service.name` |

## `detect`

| Key | Default | What it does |
|---|---|---|
| `detect.interval` | `1m` | How often signals are evaluated; at least `10s`. Raised to the metrics store's scrape interval when that's longer. |
| `detect.lag` | `1m` | How far behind now evaluation runs, so samples still on their way through remote write have landed. |
| `detect.baseline_days` | `14` | How many earlier days the baselines use, from 2 to 90. Detective reads them from the metrics store and Loki, so it needs that much history. |
| `detect.threshold` | `6` | The robust z-score (by the [median absolute deviation](https://en.wikipedia.org/wiki/Median_absolute_deviation)) a value must reach, against the usual range at this time of day, to deviate; at least 2. A signal that's already open stays open at half of it. |
| `detect.persist` | `5` | How many evaluations in a row a condition must hold to open or close a signal. |
| `detect.horizon` | `24h` | How far ahead saturation forecasts look: a disk that fills later than this isn't a signal yet. |
| `detect.critical_within` | `4h` | A forecast to full this close is critical on its own evidence. At most `horizon`. |
| `detect.disable` | none | Shipped signals to skip, by name. `detective backtest` shows what each finds. |
| `detect.ordinary_bursts` | `off` | A rule [on trial](correlation.md#ordinary-bursts-on-trial) for bursts as high and as long as their series has most days. `mark` notes on each candidate a burst opened whether the rule would hold it back from triage, and changes nothing else; `off` notes nothing. |
| `detect.traces.enabled` | on with `sources.tempo` | The [detector of new kinds of error in traces](detection.md#traces). `false` turns it off. It needs TraceQL metrics in Tempo; without them it stays off, and the Status page says why. |
| `detect.traces.known_days` | `7` | How long an error pattern stays known after its service last showed it; one not seen for longer is new again. `1` to `90`. The known patterns are kept in the store, so this may be longer than Tempo keeps traces. |
| `detect.traces.ignore_services` | none | Services, by `service.name`, whose errors are left out. |
| `detect.traces.close_after` | `30m` | How long a trace signal stays after its pattern's last error span. At least `1m`. |
| `detect.traces.open.enabled` | `false` | Let a new error pattern that [lasts](detection.md#traces) open a candidate of its own. Without it, trace signals only join other detectors' candidates, and those that last are counted in `detective_trace_errors_lasting_total`: look there first for how many it would open. |
| `detect.traces.open.sustained_for` | `15m` | How long after it began a pattern must still fail to open a candidate. At least `1m`. With more than `close_after` between failures, its signal has ended and the pattern is known. |
| `detect.traces.open.min_minutes` | `5` | In how many separate minutes it must have failed by then, however many error spans each had. With a longer `detect.interval`, in how many intervals. |
| `detect.traces.open.max_per_day` | `3` | The most trace signals that may open a candidate in 24 hours, across restarts; past it, they only join others. A service's failures at the same time make one candidate and count once. `0` means no cap. |

### The shipped signals

Detective ships a catalogue of PromQL signals for common exporters, in
[`internal/detect/catalogue.yaml`](../../internal/detect/catalogue.yaml). A signal whose metric has no series is skipped
at start; the log (INFO `signal skipped`) and the web UI's Status page say which. Skipped signals are checked again
every 10 minutes, or at each evaluation when the check failed, as when the metrics store was restarting; one whose
metric has series by then is watched from then on (INFO `signal watched`), its history read whole. A custom signal
with a shipped signal's name replaces it.

| Signal | What it watches | Detectors |
|---|---|---|
| `node_cpu` | share of the host's CPU time spent busy | deviation, shift |
| `node_cpu_throttled` | the host's processor slowing itself down once a second or more because it's too hot; needs hardware that reports it, so rarely a virtual machine | health |
| `node_memory` | share of the host's memory in use; what ZFS's cache can give back counts as available | deviation, shift, saturation |
| `node_memory_pressure` | programs waiting for memory for over a tenth of the last 10 minutes; needs a kernel that reports [pressure](https://docs.kernel.org/accounting/psi.html) | health |
| `node_disk_space` | share of a filesystem's space in use | saturation |
| `node_disk_inodes` | share of a filesystem's inodes in use | saturation |
| `node_disk_busy` | busiest disk's share of time doing I/O | deviation, shift |
| `node_network_errors` | network receive and transmit errors | deviation |
| `node_oom_kills` | processes the kernel's OOM killer ended | health |
| `node_boot` | host boot time | restart |
| `container_cpu` | CPU cores a container uses | deviation, shift, absence |
| `container_memory` | a container's working-set memory | deviation, shift |
| `container_start` | container start time | restart |
| `kube_volume_space` | share of a persistent volume's space in use | saturation |
| `kube_restarts` | container restarts Kubernetes counts | restart |
| `process_start` | process start time | restart |
| `scrape_target` | whether a scrape target exists | absence |
| `scrape_failing` | scrape targets that are down | health |
| `span_errors` | share of the requests a service receives that fail; those it makes to others aren't in it | deviation, shift |
| `span_latency` | 95th percentile duration of a service's requests | deviation, shift |
| `span_requests` | requests a service handles (drops only) | deviation |
| `loki_discarded` | log lines Loki discards | health |
| `mimir_discarded` | samples Mimir discards | health |
| `tempo_discarded` | spans Tempo discards, but for those of traces over its size limit: any service's, when there are more traces at once or more spans a second than its limits allow | health |
| `tempo_traces_too_large` | spans Tempo has discarded for an hour without a break from traces over its size limit, so something keeps making them; a burst is one big trace, and doesn't count | health |
| `remote_write_failed` | samples remote write failed to send | health |
| `remote_write_lag` | how far remote write is behind | health |
| `promtail_dropped` | log entries Promtail dropped | health |
| `loki_write_dropped` | log entries a Loki client (Alloy, the OpenTelemetry Collector) dropped | health |
| `otelcol_send_failed` | data the OpenTelemetry Collector failed to export | health |
| `build_version` | a component's version, from `*_build_info` | version |
| `container_image` | a container's image | version |
| `kube_image` | a Kubernetes container's image | version |
| `prometheus_reload` | Prometheus's configuration | reload |
| `alertmanager_reload` | Alertmanager's configuration | reload |

Each scope adds one more: `log_volume_<scope>`, its log lines a second per entity, watched for deviation, shift and
absence.

## `scopes`

Logs are analysed only for the scopes listed here; metrics are analysed for everything. A scope's lines are read
every evaluation for volume, new error messages, error messages far above their usual rate, and known failure
signatures (a full disk, I/O errors, the OOM killer). Its lines are also what triage may quote to the LLM.

| Key | Default | What it does |
|---|---|---|
| `scopes[].name` | required | A name of lower-case letters, digits, `-` and `_`. |
| `scopes[].logs` | required | A LogQL [stream selector](https://grafana.com/docs/loki/latest/query/log_queries/#log-stream-selector), such as `{namespace="shop"}`. It must narrow the streams: `{}` and match-anything selectors are refused. Filters may follow it, to read [only some of the lines](#only-the-error-lines). |
| `scopes[].mask` | none | Built-in masks to add for this scope's sake, as [`redact.mask`](#redact) takes them. |
| `scopes[].mask_patterns` | none | Masks of your own to add, as [`redact.mask_patterns`](#redact) takes them. |

A scope's masks apply to all text sent to the LLM, not only to that scope's lines, so a scope can name what its own
lines carry and the masks follow those values wherever they turn up.

### Only the error lines

A failure that only an application's log tells of is seen only when a scope reads that log. Where all its lines would
be too many, or more than you want the LLM to see, filters after the selector let Detective read only some of them:

```yaml
scopes:
  - name: apps
    logs: '{namespace=~"shop|billing"} | detected_level=~"error|critical|fatal"'
```

`detected_level` is there when Loki [detects levels](https://grafana.com/docs/loki/latest/configure/#limits_config)
(`discover_log_levels`). Otherwise filter by the text, such as
`| decolorize |~ "(?i)\\b(err|error|fatal|panic|exception)\\b"`; `decolorize` first, as a program that colours its lines
hides the words from the filter. Line filters and label filters are taken; parsers (`| json`) and formats aren't, as
they change the lines or their labels.

A scope with filters differs in three ways:

- its volume raises signals only when it rises, as fewer errors, or none, are no sign that a service went quiet;
- known failure signatures are found only in the lines the filters let through;
- triage sees only those lines too, so the evidence can't show what an application logged just before an error.

## `redact`

What's masked before anything reaches the LLM. Secrets are always masked; personal data only when you say so, here
or in a scope. [Redaction](redaction.md) says what's sent and how each mask works.

| Key | Default | What it does |
|---|---|---|
| `redact.mask` | none | Built-in masks: `ip`, `email` and `url`, each value replaced with a stable placeholder, such as `ip_3fa1`. `[ip, email]` suits most setups. |
| `redact.mask_patterns` | none | Masks of your own, as a placeholder name and a regular expression, such as `customer_id: 'cust-[0-9]{6,}'`. A pattern that matches empty text is refused. |
| `redact.mask_labels` | none | Labels whose values may name a person or a place, each value masked with a placeholder named after its label, such as `friendly_name_3fa1`: beside the label's name and, once Detective has seen the value, anywhere ([how](redaction.md#labels-values)). For example `[{ label: friendly_name, jobs: [home] }, { label: name, jobs: [sensors] }]`. |
| `redact.mask_labels[].label` | — | The label, such as a home automation entity's `friendly_name` and `entity`, or a sensor tag's `name`. Not `job`. |
| `redact.mask_labels[].jobs` | every job | The jobs whose series the label is masked in, so a common label such as `name` isn't masked in every job's series. |

These and every scope's masks apply together.

## `custom_signals`

Signals of your own, in the shipped catalogue's schema. One with a shipped signal's name replaces it.

| Key | Default | What it does |
|---|---|---|
| `custom_signals[].name` | required | A name of lower-case letters, digits and `_`, unique among the signals. |
| `custom_signals[].description` | none | What the value is, in a few words, such as `requests waiting in a service's queue`. Signal summaries, annotations and triage use it. |
| `custom_signals[].promql` | — | The query. Set this or `logql`. |
| `custom_signals[].logql` | — | A Loki metric query instead, such as `sum by (<by>) (count_over_time({job="access", status="500"}[<window>]))`. Needs `sources.loki`. |
| `custom_signals[].requires` | none | A metric that shows the signal applies, such as the one its query reads; the signal is skipped while it has no series ([which to choose](detection.md#custom-signals)). |
| `custom_signals[].detectors` | `[deviation]` | Which detectors watch it (below). |
| `custom_signals[].direction` | `both` | Which way a change matters to deviation and shift: `up`, `down` or `both`. |
| `custom_signals[].min_delta` | `0` | The smallest absolute change that counts, however unusual it is. For the health detector, the smallest value that counts. |
| `custom_signals[].min_relative` | `0` | The smallest change that counts, as a factor of the usual value either way: `1` means double or half, `0.5` half again or a third less. |
| `custom_signals[].unit` | none | How values are written: `ratio`, `bytes`, `seconds`, `cores`, `per_second` or `count`. |
| `custom_signals[].keep` | none | Labels besides the entity's that tell series apart, such as `mountpoint` or `device`. |
| `custom_signals[].levels` | `entities` | Label lists for this signal only, as in `entities.levels`, such as `{ workload: [service] }` for span metrics. |
| `custom_signals[].require` | none | Drop series that don't resolve down to this level: `scope`, `group` or `workload`. |
| `custom_signals[].limit` | — | The value that means full, for the saturation detector, such as `1` for a share. |
| `custom_signals[].restart` | `start_time` | For the restart detector, what the value is: a `start_time` timestamp or a restart `counter`. A start time with `require: scope` is a host's, or another device's, and counts for triage's [hosts that booted together](triage.md). |
| `custom_signals[].critical` | `false` | The signal firing justifies critical severity on its own, without the LLM's judgement. |
| `custom_signals[].version_label` | — | For the version detector, the label to watch, such as `version` or `image`. |

**Placeholders.** A query may use `<by>`, replaced with the entity labels plus `keep`, and `<window>`, replaced with
a rate window of at least four scrape intervals. `{{by}}` and `{{window}}` work too where the file isn't itself a
template, but Ansible and Helm would take them for their own.

**Detectors:**

| Detector | Opens a signal when | Needs |
|---|---|---|
| `deviation` | the value is far outside its usual range at this time of day; a lasting level is reported once, and again only if it keeps growing ([how](detection.md#the-detectors)) | |
| `shift` | the value moved to a new level and stayed there | |
| `saturation` | the value is still rising and forecast to reach `limit` within `detect.horizon`; it stays open while the value is at `limit` ([how](detection.md#the-detectors)) | `limit` |
| `absence` | a series that reported steadily for a day stops | |
| `restart` | something restarted 3 times within 30 minutes: a crash loop. A single restart is recorded as a change, which triage sees next to the candidates after it | `restart` |
| `health` | the value is at least `min_delta`, for counters of errors, drops and failures | |
| `version` | records a change of `version_label`'s value, such as a new version or image, rather than raising a signal | `version_label` |
| `reload` | records a configuration reload, from a reload timestamp moving, rather than raising a signal | |

## `llm`

The one OpenAI-compatible endpoint Detective uses, for classifying log templates and for triage. Without this
section, there's no triage: candidates are stored and annotated, and nothing notifies. `detective probe` tests the
endpoint and suggests `features`.

| Key | Default | What it does |
|---|---|---|
| `llm.base_url` | required | The API's base, ending before `/chat/completions`, such as `https://inference.example.com/v1`. |
| `llm.api_key_file` | none | A file holding the API key, sent as a Bearer token. Or authenticate in `http_config` instead. |
| `llm.model` | required | The model that triages. |
| `llm.classify_model` | `model` | A cheaper model for classifying log templates, which is simple and frequent. |
| `llm.requests_per_minute` | `10` | The provider's rate limit, which Detective paces its requests to. `0` turns pacing off. |
| `llm.max_retries` | `5` | Retries after a 429 or a server error, honouring `Retry-After`. |
| `llm.timeout` | `3m` | How long one request may take. A model that thinks needs longer. |
| `llm.max_tool_rounds` | `5` | Rounds of read-only queries, up to 4 each, triage may make before it must answer. Fewer leave most investigations unfinished: at 3, most were asked for their verdict while still looking. `0` for none. |
| `llm.features.tools` | `prompt` | `native` for OpenAI tool calling, or `prompt` for a JSON protocol in the prompt. |
| `llm.features.response_format` | `none` | `json_schema`, `json_object` or `none`: what the endpoint honours for a structured answer. |
| `llm.extra_body` | none | Merged into every request body, for provider options, such as `{ chat_template_kwargs: { enable_thinking: false } }` or OpenRouter's `{ provider: { zdr: true, data_collection: deny } }` ([provider routing](https://openrouter.ai/docs/guides/routing/provider-selection)). |
| `llm.classify_extra_body` | none | Merged over `extra_body` for classification only, such as to turn a thinking model's thinking off there alone. |
| `llm.provider_name` | `base_url`'s host | The provider's name in traces (`gen_ai.provider.name`). |
| `llm.http_config` | none | Proxies, TLS, or authentication other than an API key. |
| `llm.prices` | none | What each model's tokens cost, per million, by model name: `{ <model>: { input, cached_input, output } }`, such as `{ example-model: { input: 0.10, cached_input: 0.025, output: 0.40 } }`. `cached_input` is input the provider served from its cache, at `input`'s price when left out; reasoning is output. A model with a price is costed by it; one without takes the cost its provider reports, as OpenRouter does, or none. Prices as you pay them, with VAT if you pay it. See [what it costs](triage.md#what-it-costs). |
| `llm.currency` | none | The unit of `prices` and of the costs providers report, for the reports, such as `EUR`; OpenRouter reports its credits. |

## `notify`

| Key | Default | What it does |
|---|---|---|
| `notify.shadow` | `true` | Store findings and annotate them in Grafana, but send nothing to Alertmanager. Start with it on, and turn it off once the findings are worth notifying. |
| `notify.alertmanager.min_severity` | `warning` | The lowest severity that notifies: `critical`, `warning` or `info`. Only anomalies notify, and not those of low confidence; and a candidate critical on its own evidence that the LLM hasn't judged within 30 minutes. |
| `notify.alertmanager.llm_max_severity` | `warning` | The highest severity the LLM may give on its own judgement. Above it, severity needs deterministic evidence, such as a disk forecast to fill within `detect.critical_within`. |
| `notify.alertmanager.max_per_day` | `5` | A hard cap on notifications in 24 hours, counted across restarts. Findings over it are stored and logged as held back, and notify once the cap has room, the most severe first, if they still qualify. `0` means no cap. |
| `notify.alertmanager.rejudge_after` | `24h` | How long a finding's alert fires after its last judgement before the finding is [judged again](triage.md#judged-again), to check that it still deserves someone's attention; judged otherwise, the alert is resolved. Each check is a triage. At least `1h`; `0` turns the checks off. |
| `notify.alertmanager.severity_labels` | none | The `severity` label values your routing tree uses, if they aren't `critical`, `warning` and `info`, such as `{ critical: P1, warning: P2, info: P3 }`. |
| `notify.alertmanager.extra_labels` | none | Labels added to every alert, such as `{ source: detective }`. Not `alertname` or `severity`, which Detective sets. |
| `notify.grafana_annotations.tags` | `[detective]` | Tags on Detective's annotations. Annotations with these tags aren't read back as changes. |
| `notify.grafana_annotations.disabled` | `false` | Write no annotations, but still read them as changes: for a second Detective, such as a test instance, that shares a Grafana org with one whose annotations count. |

[Notifications](notifications.md) says what an alert carries, and how annotations are written.

## `suppress`

Suppression rules: problems people have judged not worth their attention again, each held back until a date.
[Notifications](notifications.md#suppression-rules) says how rules match and how feedback suggests them.

```yaml
suppress:
  - name: payment-sandbox-timeouts
    template: 4127                       # a log template's ID, as its signal names it: template/rate/4127
    entity: { container_name: checkout }
    action: skip_triage
    until: '2026-12-31'                  # a month or so ahead: rules end, and detective check warns a week before
    reason: harmless timeouts to the payment provider's sandbox
  - name: load-test                      # every signal on the load-test hosts: catalogue, learned models, logs
    entity: { host: "=~loadtest-.+" }
    action: quiet
    until: '2026-12-20'
    reason: load tests; their load is expected
```

| Key | Default | What it does |
|---|---|---|
| `suppress[].name` | required | The rule's name: lower case letters, digits, `-` and `_`. It labels `detective_suppressed_total` and the candidates it holds back. |
| `suppress[].template` | none | A log template's ID, as its signals name it (`template/new/<id>`, `template/rate/<id>`). Not with `signal`. Template IDs are each Detective's own: the web UI shows a template signal's ID in its name, such as `rate/4127`. |
| `suppress[].signal.detector` | any | The detector whose signals the rule matches, such as `deviation` or `metricml`. |
| `suppress[].signal.name` | any | The signal's name, or a list of names: a catalogue or custom signal, or a `metricml` signal's metric family. Without names, every signal (of `detector`, when it gives one) on `entity`. |
| `suppress[].entity` | any | Labels the signal's entity or series must have, such as `{ host: web1, container_name: api }`. A value that starts with `=~` is a regular expression, anchored. A rule needs `template`, `signal.name` or `entity`, so none holds back everything everywhere. |
| `suppress[].alongside` | `false` | Match the rule's signals only next to a signal a rule without `alongside` matches, in the same candidate: for signals that joined a problem people judged noise, as suggested rules do. |
| `suppress[].action` | required | `quiet`: judged as usual, never notifies, and the finding says which rule quieted it. `skip_triage`: not judged at all, so it costs no LLM; it's stored and annotated as suppressed. |
| `suppress[].until` | required | The last day the rule works, such as `'2026-12-31'`, in `timezone`; or a time in RFC 3339. Quote the date, or a tool that renders the config, such as Helm, may make it a day early. |
| `suppress[].reason` | required | Why the rule is there. The web UI shows it, and triage sees it on a matching signal in a candidate that isn't held back, as "known noise". |
| `suppress[].critical` | `false` | Hold back a critical candidate too, such as a disk about to fill. Off, a critical candidate is never held back. |

## `metricml`

Learned models of every metric series Prometheus pushes to Detective: experimental, and off by default.
[Learned models](learned-models.md) says how they work; its [push](learned-models.md#push) section has the
`remote_write` configuration and its limits, and [signals](learned-models.md#signals) what the `join` and `open`
conditions mean.

| Key | Default | What it does |
|---|---|---|
| `metricml.enabled` | `false` | Learn models of every series Prometheus's `remote_write` pushes to `POST /api/v1/write`, and raise `metricml` signals. |
| `metricml.push.cluster_label` | none | The label naming an HA pair, such as an external label for the zone: one replica of each pair is taken. Needs `replica_label`. |
| `metricml.push.replica_label` | none | The label telling an HA pair's replicas apart, such as `__replica__`: one replica of each cluster is taken, and the label is left out of the series. Without it, every replica's series are taken. |
| `metricml.push.failover` | `90s` | How long the taken replica may be silent before another's samples are taken: longer than a replica's longest silence between requests, such as the metrics store's own HA failover timeout. |
| `metricml.push.max_series` | `20000` | The most pushed series taken, and the most the models hold: new series over it are counted as `over_cap`, and the models let go of the quietest ([forgetting](learned-models.md#forgetting)). `0` means no cap. |
| `metricml.backfill` | `54h` | How much of a new series' history is read from the metrics store, once, so it's scored within minutes ([history](learned-models.md#history-for-new-series)). `0` reads nothing: new series learn from their pushes alone. |
| `metricml.backfill_rate` | `100000` | The most points a second the backfill reads, one query at a time: some 30 new series a second at a minute's step. |
| `metricml.backfill_query_rate` | `2` | The most queries a second the backfill makes. Lower either rate if the metrics store feels the reads. |
| `metricml.join.share` | `0.3` | The share of a family's scored series on one entity anomalous at once that makes a signal that joins candidates. |
| `metricml.join.min_anomalous` | `2` | How many of them at least, so one series of a small family, which is a large share of it, must meet the sustained conditions instead. |
| `metricml.join.sustained_for` | `10m` | How long one series must be anomalous to make a signal on its own. |
| `metricml.join.sustained_ratio` | `4` | How far beyond its models' tolerance that series must be, in multiples of it. |
| `metricml.join.established` | `24h` | How long that series must have been seen. Constant series never make a signal on their own. |
| `metricml.join.hold` | `0s` | How long the family must keep meeting the conditions before its signal starts, so short flaps make none. |
| `metricml.open.share` | `0.5` | The same as `join.share`, for a signal to open a candidate of its own. |
| `metricml.open.min_anomalous` | `3` | As `join.min_anomalous`, to open a candidate. |
| `metricml.open.sustained_for` | `1h` | As `join.sustained_for`, to open a candidate. |
| `metricml.open.sustained_ratio` | `8` | As `join.sustained_ratio`, to open a candidate. |
| `metricml.open.established` | `24h` | As `join.established`, to open a candidate. |
| `metricml.open.hold` | `15m` | As `join.hold`, to open a candidate. |
| `metricml.close_after` | `30m` | How long a signal's family must not meet the `join` conditions before the signal ends. |
| `metricml.max_candidates_per_day` | `10` | The most `metricml` signals promoted to open candidates in 24 hours, counted by signal, not candidate, and across restarts; over it, they only join others ([signals](learned-models.md#signals)). `0` means no cap. |
| `metricml.habitual_days` | `4` | A family whose signals were active on an entity on this many of the 7 days before is habitual there: its signals only join others' candidates, never open one ([signals](learned-models.md#signals)). `0` to `7`; `0` turns it off. |
| `metricml.join_only` | `[go_gc_.*, go_memstats_.*, go_sched_.*]` | The families whose signals only join others' candidates, never open one: regular expressions, each matched against a family's whole name, as PromQL's `=~`. The default is the Go runtime's internals; `go_goroutines` and `go_threads` aren't among them, as their growth can be a leak. `[]` lets every family open candidates ([signals](learned-models.md#signals)). |
| `metricml.workers` | `0` | How many goroutines feed, score and train the series at once. `0` is one per CPU. |
| `metricml.keep_intervals` | `7d` | How long the spans each series was anomalous in stay in the store, for its page in the web UI: about 4 KB a series at the default. At least `6h`; `0` keeps them for good. |
| `metricml.forget_after` | `24h` | How long a series may send nothing, while the rest of its data comes, before its models are let go; an HA cluster that sends nothing for a week, or this if longer, goes with its series ([forgetting](learned-models.md#forgetting)). At least `1h`; `0` keeps every series, up to `push.max_series`. |

## `alerts`

The alerts Alertmanager sends to Detective's webhook, investigated as signals: off by default.
[Investigating alerts](alerts.md) says how, with Alertmanager's side of the setup.

| Key | Default | Meaning |
|---|---|---|
| `alerts.enabled` | `false` | Take the alerts Alertmanager sends to `POST /api/alertmanager` as signals, to investigate. |
| `alerts.ignore` | none | Alertmanager-style matchers, such as `'alertname="Watchdog"'` or `'{severity="none", team=~"ops\|db"}'`: an alert any of them matches isn't taken. Detective's own alerts never are. Which alerts come at all is your routes' choice. |
| `alerts.max_per_day` | `20` | The most alerts taken in 24 hours, across restarts, whose signals may open a candidate of their own; beyond it, they only join the candidates open on their entities. `0` means no cap. |
| `alerts.enrichment.severity` | `info` | The `severity` label of the `DetectiveEnrichment` alerts sent beside the alerts, so routes can send them to a chat rather than a pager: `critical`, `warning` or `info`, mapped as `notify.alertmanager.severity_labels` says ([the enrichment](alerts.md#the-enrichment)). |
| `alerts.enrichment.max_per_day` | `50` | The most enrichments first sent in 24 hours; beyond it, a new one isn't sent, and its finding says so. Updates and resolves of those sent don't count. `0` means no cap. |
| `alerts.forget_after` | `25h` | How long a firing alert may go unheard before it's taken to have ended, when no Alertmanager's API has said so first. Alertmanager sends a firing alert's group again every `repeat_interval`, 4 hours by default. At least `1h`. |
