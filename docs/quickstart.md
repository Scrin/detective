# Quickstart

This sets up Detective with Docker Compose against your own stack, in shadow mode: it finds and judges anomalies,
shows them as Grafana annotations and in its web UI, and notifies nobody until you've seen enough of them to trust
it. Setting up takes about half an hour; deciding when to turn notifications on takes a week or two of reviewing.

Every key used here is described in the [configuration reference](technical/configuration.md).

## Try it on a demo stack first

From a clone of the repository:

```sh
docker compose -f deploy/dev/compose.yaml up --build
```

This runs [`grafana/otel-lgtm`](https://github.com/grafana/docker-otel-lgtm) (Grafana, Loki, Prometheus and Tempo in
one container), a synthetic shop that sends
logs, metrics and traces with a fault every half hour, and Detective watching it. `--build` builds Detective and its
web UI from the clone, which takes a few minutes the first time; the first fault comes within half an hour, and its
candidate a few minutes later. `docker compose -f deploy/dev/compose.yaml down -v` removes it all. Grafana is at
<http://localhost:3000> (admin/admin) and Detective's web UI at <http://localhost:8080>. Without an LLM, Detective
shows what it detects as candidates; to see triage too, uncomment the `llm` block in
[`deploy/dev/detective.yaml`](../deploy/dev/detective.yaml), point it at an endpoint, put its key in
`deploy/dev/llm_api_key`, and uncomment that file's line in [`deploy/dev/compose.yaml`](../deploy/dev/compose.yaml).

## 1. What you need

- **A metrics store with history**, with a Prometheus-compatible query API: Prometheus or Mimir (other stores with
  the same API, such as Thanos or Cortex, may work, but haven't been run). Detective learns what's usual from the
  store's own history, two weeks by default, so it detects from the start. A Prometheus that keeps only hours isn't
  enough; with less than two weeks, set [`detect.baseline_days`](technical/configuration.md#detect) to what you have.
- **Optional, each adding something:**
  - Loki: log scopes, with log volume, new error messages and known failure signatures;
  - Tempo: traces as evidence for triage;
  - Grafana: annotations on dashboards, links into Explore, and a way to reach the other backends with one token;
  - Alertmanager: notifications;
  - an OpenAI-compatible LLM endpoint: triage. Without one, Detective still detects and groups signals into
    candidates, but nothing judges them and nothing notifies.
- **PostgreSQL 15 or newer** for Detective's store: findings, feedback and the history it saves for restarts. The
  Compose file below runs one; a managed database works too, with its URL in `store.url`.
- **Docker with Compose.** The image is `ghcr.io/scrin/detective`, for amd64 and arm64. On Kubernetes, the
  manifests in `deploy/kubernetes` take this guide's place for running it ([Operations](technical/operations.md#kubernetes));
  the steps from a first configuration on are the same.

## 2. Credentials

Detective only reads, except for writing Grafana annotations and posting alerts. Give it its own credentials:

| Backend | What it needs |
|---|---|
| Metrics store, Loki, Tempo | Read access to their query APIs, with whatever they use: Basic auth, a Bearer token, client certificates, OAuth2 |
| Grafana | A Viewer [service account](https://grafana.com/docs/grafana/latest/administration/service-accounts/) token. For annotations, an Editor token of a service account of its own: in Grafana OSS, Editor can also change every dashboard in the org. Without annotations (`notify.grafana_annotations.disabled`), Viewer is enough |
| Alertmanager | Posting alerts, and reading alerts and silences, which triage uses as evidence |
| LLM | An API key |

Put each secret in a file of its own under `secrets/`. Detective reads them from files, and reads them again when
they change, so rotating one needs no restart. The image runs as UID 65532, so the files must be readable by it
(`chmod 644`). For files only you may read, run the container as your own user instead:
[Operations](technical/operations.md#the-image) shows how. `secrets/postgres_password` is a password of your choosing
for the store's database, which PostgreSQL sets when it first creates it.

To reach the backends through Grafana instead, with its Viewer token only, give each source a
`grafana_datasource_uid` instead of a `url` ([sources](technical/configuration.md#sources)).

## 3. A first configuration

Start with the metrics store alone. `detective.yaml`:

```yaml
timezone: Europe/London # where your schedules run: nightly jobs and backups make the usual range by time of day

store: # the Compose file's database, on its own network
  url: postgres://detective@postgres:5432/detective?sslmode=disable
  password_file: /run/secrets/postgres_password

sources:
  prometheus:
    url: https://metrics.example.com/prometheus # the query API's base, as Grafana's datasource has it
    http_config:
      basic_auth: { username: detective, password_file: /run/secrets/metrics_password }
```

`compose.yaml`, next to it:

```yaml
services:
  detective:
    image: ghcr.io/scrin/detective:0.2 # a release line; 0.x minor releases may change the configuration: read the release notes first
    restart: unless-stopped
    read_only: true # Detective writes nothing to disk: its state is in the database
    cap_drop: [ALL]
    security_opt: [no-new-privileges:true]
    volumes:
      - ./detective.yaml:/etc/detective/detective.yaml:ro
      - ./secrets:/run/secrets:ro
    ports:
      - "127.0.0.1:8080:8080" # this machine only, until server.auth protects it (step 8)
    depends_on: [postgres]

  postgres:
    image: postgres:18.7
    restart: unless-stopped
    environment:
      POSTGRES_USER: detective
      POSTGRES_DB: detective
      POSTGRES_PASSWORD_FILE: /run/secrets/postgres_password
    volumes:
      - ./secrets/postgres_password:/run/secrets/postgres_password:ro
      - detective-db:/var/lib/postgresql # findings, feedback and saved history: keep it, and back it up

volumes:
  detective-db:
```

Check every connection:

```sh
docker compose run --rm detective check
```

It reports each step to each backend (DNS, TCP, TLS, authentication, the API), then what Detective can use there:
history depth, scrape interval, span metrics, Grafana's datasources and permissions. Anything that fails says what
to change. It exits non-zero until everything works.

## 4. Map your entities

Detective groups series and log streams into entities: a scope (a host or cluster), a group (a project or
namespace) and a workload (a container or service). It reads them from labels:

```sh
docker compose run --rm detective discover
```

It lists the entities it finds in each backend, suggests a preset (`kubernetes`, `compose` or `prometheus`) and the
label lists to add to it, and flags entities that are labelled differently in different backends. Add what it
suggests:

```yaml
entities:
  preset: compose
  partition_labels: [availability_zone] # labels that tell HA replicas apart, if you have them
```

## 5. Logs, traces and Grafana

Logs are analysed only for the log scopes you list (`scopes`, not to be confused with an entity's scope), so you
choose what Detective reads, and what it may send to the LLM:

```yaml
sources:
  loki:
    url: https://logs.example.com
    http_config:
      basic_auth: { username: detective, password_file: /run/secrets/logs_password }
  tempo:
    url: https://traces.example.com
    http_config:
      basic_auth: { username: detective, password_file: /run/secrets/traces_password }
  grafana:
    url: https://grafana.example.com
    http_config:
      authorization: { credentials_file: /run/secrets/grafana_token }
    annotations_http_config:
      authorization: { credentials_file: /run/secrets/grafana_annotations_token }

scopes:
  - name: platform
    logs: '{compose_project=~"proxy|monitoring"}' # a stream selector; match-anything selectors are refused
```

List your applications too, if only for [their error lines](technical/configuration.md#only-the-error-lines): a failure
that only a log tells of is seen only when a scope reads that log.

Run `check` again.

## 6. Connect the LLM

```yaml
llm:
  base_url: https://inference.example.com/v1
  api_key_file: /run/secrets/llm_api_key
  model: example-model
  requests_per_minute: 10 # the provider's limit

redact:
  mask: [ip, email] # replaced with placeholders before anything reaches the LLM
```

The secrets Detective recognises are always masked; `redact` masks IP and email addresses too, in log lines, metric
labels and trace attributes alike. Add `url` if your logs carry links people share, and `mask_patterns` for
identifiers of your own, such as customer numbers ([Redaction](technical/redaction.md)).

Then ask the endpoint what it supports:

```sh
docker compose run --rm detective probe
```

It tries plain answers, structured output, native tool calls and thinking, and suggests the `features` to set; for
a model that thinks, it says how to turn thinking off with `extra_body`, and it says what the endpoint reports of
each request's tokens and cost. A model that does native tool calls and `json_schema` output triages best; without
them, Detective falls back to a JSON protocol in the prompt.

To see what triage costs, give the model's prices per million tokens in `llm.prices`, with `llm.currency`, or use a
provider that reports each request's cost; the Status page and the Overview then show the spend
([counting the cost](technical/triage.md#counting-the-cost)).

What the LLM gets is an evidence pack: the signals and their recent values, log lines from your scopes, changes,
alerts and earlier findings with the feedback and notes people gave them, all redacted as above. Pick a provider whose
terms suit that. A [`system_card`](technical/configuration.md#top-level), a short Markdown file about your environment
(what depends on what, schedules, known noise), helps it judge.

## 7. See what it would have found

Before running live, replay the last week:

```sh
docker compose run --rm detective backtest
docker compose run --rm detective backtest -triage 5
```

It runs the detectors over history and lists the candidates they would have raised, per day; `-triage 5` also judges
five of them, spread over the period, as each looked when it opened. Ten to twenty candidates a day on a small stack
is usual. If one signal makes most of them, skip it ([`detect.disable`](technical/configuration.md#detect)) or
replace it with your own version of it ([`custom_signals`](technical/configuration.md#custom_signals));
[Tuning](technical/tuning.md) has more.

## 8. Run it in shadow mode

Turn the web UI on, to review what it finds:

```yaml
server:
  web_ui: true
  auth:
    basic_auth: { username: admin, password_file: /run/secrets/ui_password } # or an authenticating proxy in front
```

Anyone who reaches the UI can read findings, evidence included, so protect it unless it's on a trusted network. The
[web UI's page](technical/web-ui.md#authentication) has the options. With the credential set, publish the port beyond
this machine (`"8080:8080"`) for the people who review findings and for a Prometheus elsewhere that scrapes
`/metrics`. Then start it:

```sh
docker compose up -d
```

[Shadow mode](technical/notifications.md#shadow-mode) is the default: findings are stored and annotated in Grafana,
and nothing goes to Alertmanager. The first start reads two weeks of history, which takes a few minutes; later starts
read only what's new. Detective reads its configuration when it starts, so after changing it,
`docker compose restart detective`.

Detective's annotations belong to the Grafana organisation, not to one dashboard. To see them on a dashboard, add an
[annotation query](https://grafana.com/docs/grafana/latest/visualizations/dashboards/build-dashboards/annotate-visualizations/)
in its settings: the Grafana datasource, filtered by tags, with the tag `detective`.

Watch Detective itself: scrape `/metrics`, load
[`deploy/prometheus/detective-rules.yaml`](../deploy/prometheus/detective-rules.yaml) into your rules, and import
[`deploy/grafana/detective.json`](../deploy/grafana/detective.json) into Grafana. The
[metrics reference](technical/metrics.md) says what each metric means.

## 9. Review the findings

In the web UI, open each finding and mark it: **useful** (key 1) when it was worth someone's attention, **noise**
(2) when it wasn't, **wrong cause** (3) when the explanation was wrong. Triage sees these labels the next time the
same problem comes up. The **Overview** shows what turning notifications on would mean: how many findings a day
would notify, and how many of those were useful ([the pages](technical/web-ui.md#the-pages)). Noise that keeps
coming back gets a suggested [suppression rule](technical/notifications.md#suppression-rules) on the Rules page.

## 10. Turn notifications on

When the overview looks right to you, add your
[Alertmanagers](https://prometheus.io/docs/alerting/latest/alertmanager/) and leave shadow mode, then restart
Detective (`docker compose restart detective`) to read the changed configuration:

```yaml
alertmanagers: # every member of the cluster
  - url: https://alertmanager.example.com/
    http_config:
      basic_auth: { username: detective, password_file: /run/secrets/alertmanager_password }

server:
  external_url: https://detective.example.com # alerts and annotations link to the finding's page (needs web_ui)

notify:
  shadow: false
  alertmanager:
    max_per_day: 5 # a hard cap
```

`detective check` shows which receiver each severity would reach. Alerts are named `DetectiveFinding` and carry a
`severity` (`critical`, `warning` or `info`, or your own values with `severity_labels`), the entity's labels and a
short `finding` ID; route them as you route any alert. [Notifications](technical/notifications.md#alertmanager) says
what else an alert carries.

## Next

- The [configuration reference](technical/configuration.md): every key, its default and what it does.
- The [metrics reference](technical/metrics.md): what Detective says about itself at `/metrics`.
- [Comparing models and prompts](technical/tuning.md#comparing-models-and-prompts), with the findings you've labelled.
- [Logging](technical/observability.md#logging) and [tracing](technical/observability.md#tracing), to see what Detective
  does.
