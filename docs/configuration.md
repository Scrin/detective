# Configuration reference

Detective reads one YAML file: `detective.yaml` in the working directory, or the file `-config` names. In the image
it's `/etc/detective/detective.yaml`. Only `store.url` and `sources.prometheus` are required to run; the
[quickstart](quickstart.md) starts from a minimal configuration, and
[`deploy/detective.example.yaml`](../deploy/detective.example.yaml) shows the common sections with comments. This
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
| `timezone` | `UTC` | Where the environment's schedules run, as an IANA name such as `Europe/London`. Baselines compare each moment with the same time of day on earlier days in this zone. |
| `system_card` | none | A Markdown or text file about the environment that triage reads: services and what depends on what, schedules such as backups, known noise, what matters most. Redacted like everything else the LLM sees. |

## `store`

The PostgreSQL database Detective keeps its state in: candidates, findings, feedback, log templates and the history
it saved for restarts. Detective itself keeps nothing on disk, so the container needs no volume; back up the
database instead. PostgreSQL 15 or newer.

- **A database of its own:** give Detective a database and a role that owns it, reachable only by Detective. It
  creates and updates its tables when it starts. The database holds evidence, LLM transcripts and people's notes,
  and so do its backups.
- **One runner per database:** `detective run` holds a lock on its database while it runs. A second `run` on the
  same database waits, logging whose the lock is, and starts when the first stops, so a restart that briefly runs
  the old and the new side by side needs nothing special. `serve`, `findings`, `feedback`, `eval` and `investigate`
  use the database alongside a running Detective.
- **Waiting for the database:** when the database can't be reached at start, `run` serves `/healthz` and
  `/metrics`, logs why, and tries again until it can, instead of exiting.
- **Checking it:** `detective check` connects as `run` would and reports TLS, the database, the server's version,
  whether Detective's tables are there or can be created, and whether a Detective runs on it. It changes nothing.
- **Passwords on the way:** a password that goes to a host beyond a private network without TLS that verifies the
  server (`sslmode` `disable`, `allow`, `prefer` or `require`) gets a warning from `check` and `run`, and shows
  under Problems now on the Status page.

| Key | Default | What it does |
|---|---|---|
| `store.url` | none | The database, as a libpq URL (`postgres://detective@db.example.com:5432/detective?sslmode=verify-full`) or key=value string. TLS is set in it: `sslmode`, `sslrootcert`, `sslcert` and `sslkey`. The standard `PG*` environment variables fill in what it leaves out. Required by `run`, `serve`, `findings`, `feedback` and `eval`; `backtest` and `investigate` use it when it's set. |
| `store.password_file` | none | A file holding the password, read for each new connection, so rotating it needs no restart. Better than a password in the URL, which ends up wherever the config does. |
| `store.max_connections` | `8` | The most connections the store opens at once, from 1 to 100. The runner holds one more, for its lock. |

Every connection names itself `detective/<version> <command>` in `application_name`, so the database's own views
show which Detective is connected, and limits a statement to 30 seconds and a wait for a lock to 10, so a stuck
database fails a call instead of stalling an evaluation. A URL can set others, such as `statement_timeout=60s`.

## `server`

Detective's own HTTP server: `/healthz` (always open), `/metrics`, the API under `/api/` and, with `web_ui`, the
web UI on every other path. A request's headers must come within 10 seconds and its body within 30; a connection idle
for two minutes is closed. Responses have no time limit, so the live displays' streams can last.

| Key | Default | What it does |
|---|---|---|
| `server.listen` | `:8080` | Address to listen on, as `host:port`. |
| `server.tls.cert_file` | none | Serve HTTPS with this certificate. Both files are read again when they change. |
| `server.tls.key_file` | none | The certificate's key. Required with `cert_file`. |
| `server.tls.client_ca_file` | none | Also require client certificates signed by this CA, except on `/healthz`. |
| `server.auth.basic_auth.username` | none | Require Basic auth with this user on `/api`, the web UI and, unless `metrics_auth` is false, `/metrics`. |
| `server.auth.basic_auth.password_file` | none | The file holding the password. Required with `username`. |
| `server.auth.bearer_token_file` | none | Require this Bearer token instead of Basic auth. Browsers can't send one, so the web UI then needs a reverse proxy that adds it. |
| `server.metrics_auth` | `true` with `auth` | `false` leaves `/metrics` open for scraping while the rest needs the credential. |
| `server.web_ui` | `false` | Serve the web UI. It has no login of its own: it's protected as the API is. See the README's [Web UI](../README.md#web-ui) section. |
| `server.external_url` | none | Where people reach the web UI, such as `https://detective.example.com`, for links to findings in alerts and Grafana annotations. Needs `web_ui`, and no path: the UI is served at the root of its host. |
| `server.allowed_hosts` | none | Without `auth`, the names Detective answers to besides IP addresses, names without a dot, names under `.localhost`, `.local`, `.internal`, `.home.arpa`, `.lan` and `.svc`, and `external_url`'s and `listen`'s host. A request to another name gets a 403 (see below). `*` answers every name. |

`detective_auth_refused_total{reason}` counts the requests refused for their credential: `no credential`, `wrong
credential` or `no client certificate`. While wrong credentials keep coming, a WARN, `wrong credentials`, says how
many at most once a minute. Detective doesn't slow down guessing; a reverse proxy in front can.

Without `auth`, Detective trusts everyone who reaches its port: they can read findings, give feedback, change log
levels and, with the learned models, push series. It answers only requests addressed to its own names, so a web page
someone on that network opens can't reach it through their browser: a page can point a name of its own at
Detective's address after it loads (DNS rebinding), but its requests still carry that name. A request to another name
gets a 403 and counts as `unknown host`, with a WARN, `unknown hosts`, at most once a minute naming the last one. If
people or Prometheus reach Detective by a name it doesn't know, add the name to `allowed_hosts`. Anything reachable
beyond a trusted network needs `auth` and TLS, or an authenticating reverse proxy.

## `log`

| Key | Default | What it does |
|---|---|---|
| `log.level` | `info` | `trace`, `debug`, `info`, `notice`, `warn`, `error` or `critical`. The README's [Logging](../README.md#logging) section says what each level logs. `-log-level` overrides it. |
| `log.format` | `json` | `json` or `text`, for `run` and `serve`. The other commands write text to stderr. |
| `log.components` | none | Levels for single components, such as `{ llm: debug, query: trace }`, over `level`. |
| `log.summary_every` | `1h` | How often an INFO line sums up what happened in the period. `0` turns it off. |

## `tracing`

Detective's own traces, sent as OTLP over HTTP. Without this section, tracing is off, unless the standard `OTEL_*`
variables turn it on. The README's [Tracing](../README.md#tracing) section describes the spans.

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
| `sources.grafana.annotations_http_config` | `http_config` | The credential that writes annotations: an Editor token in Grafana OSS. Without it, `http_config` is used, which then needs the Editor role. A credential that's refused turns annotations off, with an ERROR that says so. The Editor role can also change every dashboard in the org, so give it a service account of its own; where Grafana's role-based access allows it (Enterprise, Cloud), a role with only the annotation permissions is enough. |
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
| `entities.sources` | none | Label lists for one source (`loki`, `metrics` or `traces`), over `levels`, such as `{ loki: { workload: [container_name, unit, filename] } }`. |
| `entities.partition_labels` | none | Labels that tell replicas or zones apart, such as an HA pair's: kept on the evidence, but they don't split one entity into several. |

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
| `detect.threshold` | `6` | The robust z-score a value must reach, against the usual range at this time of day, to deviate; at least 2. A signal that's already open stays open at half of it. |
| `detect.persist` | `5` | How many evaluations in a row a condition must hold to open or close a signal. |
| `detect.horizon` | `24h` | How far ahead saturation forecasts look: a disk that fills later than this isn't a signal yet. |
| `detect.critical_within` | `4h` | A forecast to full this close is critical on its own evidence. At most `horizon`. |
| `detect.disable` | none | Shipped signals to skip, by name. `detective backtest` shows what each finds. |

### The shipped signals

Detective ships a catalogue of PromQL signals for common exporters, in
[`internal/detect/catalogue.yaml`](../internal/detect/catalogue.yaml). A signal whose metric has no series is skipped
at start; the log (INFO `signal skipped`) and the web UI's Status page say which. Skipped signals are checked again
every 10 minutes, or at each evaluation when the check failed, as when the metrics store was restarting; one whose
metric has series by then is watched from then on (INFO `signal watched`), its history read whole. A custom signal with a shipped signal's name replaces it.

| Signal | What it watches | Detectors |
|---|---|---|
| `node_cpu` | share of the host's CPU time spent busy | deviation, shift |
| `node_memory` | share of the host's memory in use | deviation, shift, saturation |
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
| `span_errors` | share of a service's requests that fail | deviation, shift |
| `span_latency` | 95th percentile duration of a service's requests | deviation, shift |
| `span_requests` | requests a service handles (drops only) | deviation |
| `loki_discarded` | log lines Loki discards | health |
| `mimir_discarded` | samples Mimir discards | health |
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
| `scopes[].logs` | required | A LogQL stream selector, such as `{namespace="shop"}`. It must narrow the streams: `{}` and match-anything selectors are refused. |
| `scopes[].mask` | none | Built-in masks to add for this scope's sake, as [`redact.mask`](#redact) takes them. |
| `scopes[].mask_patterns` | none | Masks of your own to add, as [`redact.mask_patterns`](#redact) takes them. |

A scope's masks apply to all text sent to the LLM, not only to that scope's lines, so a scope can name what its own
lines carry and the masks follow those values wherever they turn up.

## `redact`

Everything sent to the LLM is redacted first: the evidence, the log lines triage reads, tool results, entity names
and the system card. Secrets (tokens, passwords, keys, credentials in URLs) are always masked. Personal data is
masked only when you say so, here or in a scope; with neither, client addresses, emails and user IDs in metric
labels, trace attributes and log lines reach the LLM as they are.

| Key | Default | What it does |
|---|---|---|
| `redact.mask` | none | Built-in masks: `ip`, `email` and `url` (whole links, also JSON-escaped or percent-encoded inside another URL). What they match is replaced with a stable placeholder, such as `ip_3fa1`, before anything reaches the LLM. `[ip, email]` suits most setups; `url` also hides the upstream addresses in proxy errors, which triage often needs to tell what failed. |
| `redact.mask_patterns` | none | Masks of your own, as a placeholder name and a regular expression, such as `customer_id: 'cust-[0-9]{6,}'`. A pattern that matches empty text is refused. |
| `redact.mask_labels` | none | Labels whose values may name a person or a place, masked wherever they're written for the LLM, each value with a stable placeholder named after its label, such as `friendly_name_3fa1`. Beside the label's name, in these forms: a selector or list of labels (`name="v"`, `name=v`, and the other matchers), JSON and Python dicts (`"name": "v"`, `'name': 'v'`), JSON inside a JSON string (`\"name\":\"v\"`) and after a colon (`name: v`); an unquoted value runs on over spaces until punctuation, an `@` or the next `label=`, as in a Home Assistant state's `friendly_name=Living Room Lamp, …`. And wherever it's written, as words of its own, once Detective knows the value: it learns them from the learned models' series as they come, and every hour from the label's values in the metrics store and Loki over the last day, in the jobs given (`detective_redact_known_values` counts them; up to 10,000 a label). A value that's a single word of letters, such as `Sun` or `Kitchen`, or shorter than three characters, is masked beside its label's name only, as elsewhere it could be an ordinary word, such as the day in a timestamp; a name with a space, a digit or punctuation, such as `Living Room Lamp` or `light.hall`, is masked anywhere. For example `[{ label: friendly_name, jobs: [home] }, { label: name, jobs: [sensors] }]`. |
| `redact.mask_labels[].label` | — | The label, such as a home automation entity's `friendly_name` and `entity`, or a sensor tag's `name`. Not `job`. |
| `redact.mask_labels[].jobs` | every job | The jobs whose series the label is masked in. A value's job is the `job` label beside it, in the same braces or else on the same line, as in a signal's summary that ends with its entity; where the text gives none, as in a breakdown by the label or a log line's fields, the value is masked. Without `jobs`, a common label such as `name` is masked in every job's series, such as containers' names. |

These and every scope's masks apply together. A placeholder is the same for the same value for as long as
Detective runs, so triage can still see that two lines are about the same address, and it's keyed with a random key,
so it can't be reversed by hashing guesses.

## `custom_signals`

Signals of your own, in the shipped catalogue's schema. One with a shipped signal's name replaces it.

| Key | Default | What it does |
|---|---|---|
| `custom_signals[].name` | required | A name of lower-case letters, digits and `_`, unique among the signals. |
| `custom_signals[].description` | none | What the value is, in a few words, such as `requests waiting in a service's queue`. Signal summaries, annotations and triage use it. |
| `custom_signals[].promql` | — | The query. Set this or `logql`. |
| `custom_signals[].logql` | — | A Loki metric query instead, such as `sum by (<by>) (count_over_time({job="access", status="500"}[<window>]))`. Needs `sources.loki`. |
| `custom_signals[].requires` | none | A metric that shows the signal applies: the one its query reads or, when that one appears only with its first event (a counter with labels, such as discards by reason), one the component always has, such as its `build_info`. The signal is skipped, and says why, while it has no series; Detective checks again every 10 minutes, and at each evaluation when the check itself failed. |
| `custom_signals[].detectors` | `[deviation]` | Which detectors watch it (below). |
| `custom_signals[].direction` | `both` | Which way a change matters to deviation and shift: `up`, `down` or `both`. |
| `custom_signals[].min_delta` | `0` | The smallest absolute change that counts, however unusual it is. For the health detector, the smallest value that counts. |
| `custom_signals[].min_relative` | `0` | The smallest change that counts, as a factor of the usual value either way: `1` means double or half, `0.5` half again or a third less. |
| `custom_signals[].unit` | none | How values are written: `ratio`, `bytes`, `seconds`, `cores`, `per_second` or `count`. |
| `custom_signals[].keep` | none | Labels besides the entity's that tell series apart, such as `mountpoint` or `device`. |
| `custom_signals[].levels` | `entities` | Label lists for this signal only, as in `entities.levels`, such as `{ workload: [service] }` for span metrics. |
| `custom_signals[].require` | none | Drop series that don't resolve down to this level: `scope`, `group` or `workload`. |
| `custom_signals[].limit` | — | The value that means full, for the saturation detector, such as `1` for a share. |
| `custom_signals[].restart` | `start_time` | For the restart detector, what the value is: a `start_time` timestamp or a restart `counter`. |
| `custom_signals[].critical` | `false` | The signal firing justifies critical severity on its own, without the LLM's judgement. |
| `custom_signals[].version_label` | — | For the version detector, the label to watch, such as `version` or `image`. |

**Placeholders.** A query may use `<by>`, replaced with the entity labels plus `keep`, and `<window>`, replaced with
a rate window of at least four scrape intervals. `{{by}}` and `{{window}}` work too where the file isn't itself a
template, but Ansible and Helm would take them for their own.

**Detectors:**

| Detector | Opens a signal when | Needs |
|---|---|---|
| `deviation` | the value is far outside its usual range at this time of day, and isn't a level the series has kept since its last deviation began: a level reported once isn't reported again at every hour the usual range is narrower. One that lasts six hours is taken as the series' new level, and reported again once twice as far past the usual range as it went on average, such as a leak that keeps growing | |
| `shift` | the value moved to a new level and stayed there | |
| `saturation` | the value is forecast to reach `limit` within `detect.horizon`, by a line fitted over the last 6 or 24 hours; or within the hour, by a line over the last hour, so a fill in minutes is caught. Its signal stays open while the value is at `limit` (within 1%), though no longer rising; a value already at `limit` and flat opens none, as a volume kept full on purpose isn't filling | `limit` |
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
| `llm.max_tool_rounds` | `3` | Rounds of read-only queries triage may make before it must answer. `0` for none. |
| `llm.features.tools` | `prompt` | `native` for OpenAI tool calling, or `prompt` for a JSON protocol in the prompt. |
| `llm.features.response_format` | `none` | `json_schema`, `json_object` or `none`: what the endpoint honours for a structured answer. |
| `llm.extra_body` | none | Merged into every request body, for provider options, such as `{ chat_template_kwargs: { enable_thinking: false } }` or OpenRouter's `{ provider: { zdr: true, data_collection: deny } }`. |
| `llm.classify_extra_body` | none | Merged over `extra_body` for classification only, such as to turn a thinking model's thinking off there alone. |
| `llm.provider_name` | `base_url`'s host | The provider's name in traces (`gen_ai.provider.name`). |
| `llm.http_config` | none | Proxies, TLS, or authentication other than an API key. |

## `notify`

| Key | Default | What it does |
|---|---|---|
| `notify.shadow` | `true` | Store findings and annotate them in Grafana, but send nothing to Alertmanager. Start with it on, and turn it off once the findings are worth notifying. |
| `notify.alertmanager.min_severity` | `warning` | The lowest severity that notifies: `critical`, `warning` or `info`. Only anomalies notify, and not those of low confidence; and a candidate critical on its own evidence that the LLM hasn't judged within 30 minutes. |
| `notify.alertmanager.llm_max_severity` | `warning` | The highest severity the LLM may give on its own judgement. Above it, severity needs deterministic evidence, such as a disk forecast to fill within `detect.critical_within`. |
| `notify.alertmanager.max_per_day` | `5` | A hard cap on notifications in 24 hours. Findings over it are stored and logged as held back. `0` means no cap. |
| `notify.alertmanager.severity_labels` | none | The `severity` label values your routing tree uses, if they aren't `critical`, `warning` and `info`, such as `{ critical: P1, warning: P2, info: P3 }`. |
| `notify.alertmanager.extra_labels` | none | Labels added to every alert, such as `{ source: detective }`. Not `alertname` or `severity`, which Detective sets. |
| `notify.grafana_annotations.tags` | `[detective]` | Tags on Detective's annotations. Annotations with these tags aren't read back as changes. |
| `notify.grafana_annotations.disabled` | `false` | Write no annotations, but still read them as changes: for a second Detective, such as a test instance, that shares a Grafana org with one whose annotations count. |

Each candidate's annotation is created when it opens, updated as signals join it and when it's judged, and given its
end when it ends. A write Grafana doesn't take is tried again each evaluation, as the candidate is then, for up to an
hour (`detective_annotations_unwritten`); a credential Grafana refuses turns annotations off until a restart. The
Status page says so in either case.

Alerts are named `DetectiveFinding`. Their labels are the severity, the entity's labels, a short `finding` ID and
`extra_labels`; their annotations hold the title, a description, the triage's `trace_id`, an `explore_url` into
Grafana and, with `server.external_url`, a `finding_url` to the finding's page, which is also the alert's
`generatorURL`.

## `suppress`

Suppression rules: problems people have judged not worth their attention again. A rule matches a log template, a
signal, or every signal on the entities its labels pick, such as a sandbox host. A candidate is held back only when
every signal in it that can open a candidate matches a rule, at least one of them a rule without `alongside`, so a
real problem next to known noise is triaged and notifies as usual. Each rule has an end, and a critical candidate is
held back only by a rule that says so.

```yaml
suppress:
  - name: media-proxy-noise
    template: 2150                       # a log template's ID, as its signal names it: template/rate/2150
    entity: { container_name: media-repo }
    action: skip_triage
    until: '2026-12-31'                  # a month or so ahead: rules end, and detective check warns a week before
    reason: harmless failures to fetch remote media
  - name: dev-box                        # every signal on the dev boxes: catalogue, learned models, logs
    entity: { host: "=~dev\\..+" }
    action: quiet
    until: '2026-12-20'
    reason: a sandbox; its load is its users' business
```

| Key | Default | What it does |
|---|---|---|
| `suppress[].name` | required | The rule's name: lower case letters, digits, `-` and `_`. It labels `detective_suppressed_total` and the candidates it holds back. |
| `suppress[].template` | none | A log template's ID, as its signals name it (`template/new/<id>`, `template/rate/<id>`). Not with `signal`. Template IDs are each Detective's own: the web UI shows a template signal's ID in its name, such as `rate/2150`. |
| `suppress[].signal.detector` | any | The detector whose signals the rule matches, such as `deviation` or `metricml`. |
| `suppress[].signal.name` | any | The signal's name, or a list of names: a catalogue or custom signal, or a `metricml` signal's metric family. Without names, every signal (of `detector`, when it gives one) on `entity`. |
| `suppress[].entity` | any | Labels the signal's entity or series must have, such as `{ host: web1, container_name: api }`. A value that starts with `=~` is a regular expression, anchored. A rule needs `template`, `signal.name` or `entity`, so none holds back everything everywhere. |
| `suppress[].alongside` | `false` | Match the rule's signals only next to a signal a rule without `alongside` matches, in the same candidate: never alone, and never marked as known noise for triage. For signals that joined a problem people judged noise, as suggested rules do, since people judged the problem, not them. |
| `suppress[].action` | required | `quiet`: judged as usual, never notifies, and the finding says which rule quieted it. `skip_triage`: not judged at all, so it costs no LLM; it's stored and annotated as suppressed. |
| `suppress[].until` | required | The last day the rule works, such as `'2026-12-31'`, in `timezone`; or a time in RFC 3339. Quote the date: a tool that renders the config, such as Helm, may otherwise turn it into midnight UTC of that day, a day early. A month ahead is a good start; renew it on purpose if the noise is still noise. |
| `suppress[].reason` | required | Why the rule is there. The web UI shows it, and triage sees it on a matching signal in a candidate that isn't held back, as "known noise". |
| `suppress[].critical` | `false` | Hold back a critical candidate too, such as a disk about to fill. Off, a critical candidate is never held back. |

A candidate held back by `skip_triage` is triaged after all once a signal no rule matches joins it, or its rule ends.
Of several rules matching one candidate, `quiet` wins over `skip_triage`. Annotations of held-back candidates carry
the tags `suppressed` and `suppressed:<name>`. At start the log names each rule that has ended (NOTICE
`suppression rule ended`), and `detective check` lists each rule with what it covers in words, such as "every signal on host=dev1", and warns about rules ending within a week and those that have ended.

People's feedback suggests rules. The web UI's Rules page and `detective rules` list each rule with what it held back
in the last 30 days, and the rules the feedback of those days suggests: a problem (the same signal on the same thing,
whichever detector found it) with two findings marked noise, and none useful or of the wrong cause, gets the narrowest
rules that hold back its candidates marked noise, as YAML to add here: a rule for each log template on each entity, and
one for the other signals on each entity, with their names. As a candidate is held back only when every signal in it
matches a rule, a signal that joined the problem's candidates gets a rule too, unless a working rule matches it
already: an `alongside` one, so it's held back only next to the problem's own signal, and a real problem it turns up
in is judged without a known-noise mark on it. The rules are `skip_triage` when every finding of the problem was
judged expected, otherwise `quiet`, until 30 days ahead, and never `critical`: the suggestion says when some of the
candidates were critical. A problem with one noise label is listed as one more label away. `detective rules -suggest` prints only the suggested
YAML. Nothing is added by itself: read the findings behind a suggestion before adding it.

## `metricml`

Learned models of metric series: each series Prometheus pushes to Detective gets a ring of small models of how it has
behaved lately, and a series that stops behaving as it has is anomalous. An entity's anomalous series of one metric
family make a `metricml` signal. It starts as one that only joins other detectors' candidates, as evidence, and draws
no other signal into them; it's promoted to open a candidate of its own when its family also meets the `open`
conditions, at most `max_candidates_per_day` signals a day. Experimental, and off by default.

| Key | Default | What it does |
|---|---|---|
| `metricml.enabled` | `false` | Learn models of the series Prometheus's `remote_write` sends to `POST /api/v1/write` (see below), every one of them, and raise `metricml` signals. |
| `metricml.push.cluster_label` | none | The label naming an HA pair, such as an external label for the zone: one replica of each pair is taken. Needs `replica_label`. |
| `metricml.push.replica_label` | none | The label telling an HA pair's replicas apart, such as `__replica__`. Only one replica of each cluster is taken, and another once it has been silent for longer than `failover`; the label is left out of the series, as the metrics store's HA deduplication leaves it out. Without it, every replica's series are taken as series of their own. |
| `metricml.push.failover` | `90s` | How long the taken replica of a cluster may be silent before another's samples are taken. Make it longer than a replica's longest silence between requests: with a scrape interval of a minute, and only some series sent, that can be most of a minute. Shorter, the replicas take turns, and as they scrape at different moments, a counter's rate jumps at each turn. The metrics store's own HA failover timeout, such as Mimir's `ha_tracker_failover_timeout`, is a good value. |
| `metricml.push.max_series` | `20000` | The most pushed series taken, and the most the models hold. A series silent for 15 minutes leaves room for another, while its models stay for `forget_after`; over it, new series are counted (`detective_metricml_push_samples_total{result="over_cap"}`), not taken. When the models hold more, those that have sent nothing longest, at least 15 minutes, are let go before `forget_after`, down to 95% of it (`detective_metricml_forgotten_series_total{reason="full"}`), so a churn of series can't outgrow it. `0` means no cap. |
| `metricml.backfill` | `54h` | How much of a new series' history is read from the metrics store, once, so the series is scored within minutes rather than learning for days (see below). 54 hours trains most of a ring of 18 models, one every 3 hours. `0` reads nothing: new series learn from their pushes alone. |
| `metricml.backfill_rate` | `100000` | The most points a second the backfill reads, one query at a time. 54 hours at a minute's step is 3,241 points a series, so some 30 series a second: a million new series take about 9 hours. Lower it if the metrics store feels the reads. |
| `metricml.backfill_query_rate` | `2` | The most queries a second the backfill makes. A group of a few series is read in 3 queries, so 2 a second reads some 40 small groups a minute; large groups are held back by `backfill_rate` instead. Lower it if the metrics store's query path shows the reads. |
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
| `metricml.max_candidates_per_day` | `10` | The most `metricml` signals promoted to open candidates in 24 hours. It counts signals, not candidates: one event that makes several families' signals on one entity at once, such as a filesystem's free, available and size bytes, takes one each, though they end up in one candidate. Over it, they only join others (`detective_metricml_signals_total{tier="capped"}`). `0` means no cap. A restart carries on where the cap stood, saved with each checkpoint: the last day's promotions still count, a signal promoted before it is still promoted, and one the cap held back still waits. |
| `metricml.workers` | `0` | How many goroutines feed, score and train the series at once. `0` is one per CPU. |
| `metricml.keep_intervals` | `7d` | How long the spans each series was anomalous in stay in the store, for its page in the web UI, which shows the last 7 days: older ones serve nothing there. They're deleted at start and once a day. On a calm stack a series has about one a day, some 600 bytes with its indexes: at the default, some 4 KB a series, 100 MB for 25,000 series. At least `6h`, the training window a restart restores them from; `0` keeps them for good. |
| `metricml.forget_after` | `24h` | How long a series may send nothing, while the rest of its data comes, before its models are let go, with their memory and saved state. Until then a series that comes back, such as a machine off overnight, scores again at once; after, it's a new series, and the backfill reads its history again. Only time data comes counts: while Detective is stopped, nothing reaches it, or an HA cluster (`push.cluster_label`) sends nothing for 15 minutes or more, no series grows more silent, so an outage doesn't let go of every series at once. A cluster that sends nothing for a week, or `forget_after` if longer, while the rest send is gone, as a cluster shut down is, and all its series with it; a shorter outage of one site keeps its models, which matters most for series with no history in the metrics store, which can only learn again from their pushes. Where series are replaced, such as containers recreated, the models hold the last `forget_after` of them besides those sending, up to `push.max_series` in all. At least `1h`; `0` keeps every series, up to `push.max_series`. |

### Push with `remote_write`

Prometheus sends the samples as it scrapes them, so the models query the metrics store only for new series' history,
and score each sample as it comes: the LED wall and the jury move with every request, every few seconds. Add a
`remote_write` to the Prometheus servers that scrape the series, pointing at Detective's server with its credential.
Without `server.auth` or client certificates, anyone who reaches Detective's port can push: keep it on a trusted
network, or behind a reverse proxy that authenticates Prometheus. `detective run` and `detective check` say how push is
protected.
Every series it sends is modelled, up to `push.max_series`, so choose them there, with `write_relabel_configs`; leave
out histograms' buckets, which the models don't use:

```yaml
remote_write:
  - url: https://detective.example.com/api/v1/write
    authorization: { credentials_file: /etc/prometheus/detective_token }   # server.auth's token
    write_relabel_configs:
      - source_labels: [job]
        regex: node-exporter|docker-stats
        action: keep
      - source_labels: [__name__]
        regex: .+_bucket
        action: drop
```

Each sample is dated to the step at or after its scrape, as a range query reads it. A histogram's or summary's `_sum`
waits a few seconds for its `_count` of the same scrape, which Prometheus sends separately, and the two become their
mean. Signals step once an evaluation, at the newest step. Of each cluster, one replica's samples are taken; once it
has been silent for longer than `metricml.push.failover`, the next replica to send is taken instead, and what that one
sent in the meantime is lost, as in the metrics store's HA deduplication. Requests are `remote_write` 1.0
(Prometheus's default), up to 10 MB as sent and 64 MB decoded, 100,000 series with samples, 500,000 samples and 256
labels a series; a larger one gets a 413, which Prometheus doesn't send again: lower `max_samples_per_send` in its
`queue_config`. Eight bodies are read at once and two decode; others wait a few seconds, then get a 503, which
Prometheus sends again; so does a request while Detective starts or stops. A body that doesn't come whole within 30
seconds gets a 408. A sample more than 10 minutes after the request or a day before it is left out,
counted as `out_of_bounds`: a clock gone wrong, or a sender writing times in another unit. A series with more than
64 labels, or more than 4 KiB of label names and values, is left out, counted as `label_limit`; one without a metric
name, or with an empty name or one that isn't UTF-8, as `invalid_name`. Names that aren't plain Prometheus names, such
as OpenTelemetry's with dots, are taken, and quoted in the queries Detective writes of them, as Prometheus 3 reads
them. Pushes are trusted as
they come: anyone who can push can send a real series' samples, or send as a replica of a cluster, and once the
elected replica has been silent for `push.failover`, or after a start, the first replica heard is taken, so a sender
that keeps pushing as one keeps the real replicas' samples out. Give push only to the Prometheus servers that send
it. A request when the learned models are off gets a 404,
which Prometheus doesn't send again. Native histograms and exemplars aren't used; metric metadata is read once at a
start, to type the series.

The models are saved in the store every 10 minutes and at a stop, and a start restores them, reading no history. A
stop also saves where each series stands, its last values and its state, and refuses pushes from then on, so
Prometheus keeps them; the next start puts the series back where they stood, and Prometheus sends what it kept, so
no series misses a beat. After a crash the series start their run again at their next sample, unscored for about 9
minutes. The first training after a start learns from what came since the start, as the window of values it trains on
isn't saved.

A series new to Detective, one no start restored, such as one Prometheus has just been told to send, has its history
read from the metrics store once, `metricml.backfill` of it, through the `prometheus` backend's connection. Its first
pushed sample queues it, in the background, with a query for its metric family, `job` and `instance` that its neighbours
queued meanwhile share. A query reads up to a day of the group's history, less for a large group, so a response holds at
most some 500,000 points; the queries go one at a time, paced to `metricml.backfill_rate` points and
`metricml.backfill_query_rate` queries a second, so a million new series at once are a steady trickle to the metrics
store rather than a burst. The history trains models aside, as the pushes would have, and the series takes them, its
training window and the time it was first seen, so it's scored from its next sample. Until then it learns from its
pushes, as does a series the metrics store doesn't have, or has with nothing to learn from, such as a summary's quantile
that is NaN throughout: scored once it has models of its own, about 70 minutes after its first sample, its ring full in
two days. Its first three models train on all it sent, as a young model finds much of what it hasn't seen yet unusual;
from then on, training leaves out the spans the models found anomalous. Either way the series is saved, so a restart
within two days restores it rather than reading it again. A read that fails is tried again a minute later, then two, and
up to half an hour apart. The reads count with Detective's others (`detective_queries_total{backend="prometheus"}`), as
triage sees them.

The web UI's Metric ML page shows the models, and the Status page a card of their numbers. The Status page's problems
say when push has taken nothing for 5 minutes, when the models take more than half the evaluation interval, when the
backfill's reads fail, and when a new series has waited for its history an hour longer than reading the queue at
`metricml.backfill_rate` and `backfill_query_rate` takes. The shipped rules alert on the first three (`DetectiveMetricMLPushSilent`,
`DetectiveMetricMLSlow`, `DetectiveMetricMLBackfillFailing`), and on signals held back by the daily cap
(`DetectiveMetricMLCapHit`).

## Memory

Detective sets Go's soft memory limit when it starts, so the collector runs harder as the heap nears it, rather than
letting the heap grow to twice what's live: `GOMEMLIMIT` when it's set; otherwise 90% of the container's memory limit
(cgroup v2's `memory.max`, or v1's `memory.limit_in_bytes`, the lowest of its control group's and its parents');
otherwise 90% of the machine's memory. The other 10% is for memory Go doesn't count or hasn't returned yet. The
`starting` log line and `detective_memory_limit_bytes` say which it took. The limit never refuses memory: below it
nothing changes, near it the collector spends more CPU, and if what's live outgrows it, the heap passes it until the
container or the machine stops Detective. On a machine shared with other services the machine's limit doesn't
protect them: give Detective a container limit of its own, or set `GOMEMLIMIT`.

So the limit doesn't size Detective; the memory it's given does. Without the learned models Detective needs about
60–100 MB. Each series the learned models take adds about 8 KB until it has sent nothing for `metricml.forget_after`, a day by default: count the series replaced in a day, such as containers recreated, with those sending, up to `metricml.push.max_series` in all. Give Detective memory with room
above that, and the limit holds it there. Measured on synthetic series shaped like a typical stack's; labels and
scrape intervals move the numbers:

| Series | Running | Container limit |
|---|---|---|
| 1,000 | ~70 MB | 256 MB |
| 15,000 | ~180 MB | 512 MB |
| 50,000 | ~450 MB | 1.25 GB |
| 100,000 | ~0.85 GB | 2 GB |

The Status page says when the heap left after a collection (`go_gc_heap_live_bytes`) passes 80% of the limit, and the
shipped rule `DetectiveMemoryNearlyFull` alerts on it: send fewer series (Prometheus's `write_relabel_configs`, or
`metricml.push.max_series`), or give Detective more memory.
