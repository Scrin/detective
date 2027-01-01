# The web UI and the API

Detective can serve a web UI for reviewing findings, over the same HTTP API that scripts can use. It's off by
default; `server.web_ui: true` turns it on.

## The pages

![A finding's page: its verdict, severity and confidence, the probable cause with the evidence it cites, a cause the verifier dropped, the timeline of its signals, its earlier judgement, and buttons for feedback](../images/finding.png)

- **Findings:** a list of what's new, each finding with its verdict, the evidence its causes cite, what the verifier
  changed, the signals, the model's tool calls, what each judgement cost, and buttons for feedback; with
  [`alerts`](alerts.md), the alerts that joined its candidate, what its judgement says is behind each, and what became
  of the judgement sent beside them. A finding that notified says whether its alert still fires, and if it was
  resolved before the finding ended, when and why: judged again, checked again while it fired, or marked noise, which
  also holds the problem back at that severity; one the daily cap holds back says since when ([Notifications](notifications.md#alertmanager)). Keyboard shortcuts cover the whole review.
- **Candidates:** what detection found before triage, including the candidates without a finding: those waiting for
  triage, those Detective wasn't running to triage, and every candidate when Detective has no LLM configured. With
  [`detect.ordinary_bursts: mark`](correlation.md#ordinary-bursts-on-trial), a candidate's page and its finding's say
  what the rule on trial would have done with it.
- **Overview:** what Detective found over a period and how well it judged it:
  - a funnel from signals to notifications;
  - findings and signals a day;
  - the feedback by verdict and severity, and how each triage prompt version did;
  - the signals, entities and problems that make the most noise, and how triage went;
  - what the LLM cost: a day, by prompt version, and this month so far with the month at the last week's rate;
  - with `metricml`, the candidates the learned models opened alone, led or joined, with their findings' feedback
    against the candidates without them.

  In shadow mode it's how to decide when to turn notifications on: how many findings a day would notify, and how many
  of those were useful.
- **Rules:** the suppression rules, what each held back, and the rules noise feedback suggests
  ([Notifications](notifications.md#suppression-rules)).
- **Status:** leads with what's wrong with Detective now, if anything: evaluations stalled, reads of a signal or a
  scope's logs failing, store writes or reads failing, the LLM failing or its spending limit reached, triage falling
  behind, notifications unsent, annotations refused or unwritten, classification behind, a signal skipped that
  shouldn't be, a credential over plain HTTP, memory near its limit, and with `metricml` the learned models taking no
  pushes, too slow, or their backfill failing or behind. Each says what to do and which metric to graph. Below them,
  panels on Detective itself, evaluation, triage and the LLM (requests, tokens and cost by purpose), logs, delivery
  (with the findings' alerts firing, the longest first, so one firing for days is seen), the store, with `metricml` the learned models, and with `alerts` the alerts firing and the enrichments sent over the
  last day, then the signals. Log levels can be changed here too
  ([Logging](observability.md#logging)).
- **Metric ML** and **`/showcase`:** with `metricml.enabled`, the learned models and their live displays
  ([Learned models](learned-models.md#the-metric-ml-page)).

### The Status page's problems

Each problem says what's wrong in plain words, with what to do and the metric to graph; `GET /api/status` gives them
with their `kind`, worst first.

| Kind | When |
|---|---|
| `stalled` | Evaluations have stopped, usually for a source Detective can't reach |
| `store_failing` | Store reads or writes failed in the last 30 minutes: what isn't saved is lost at the next restart |
| `reads_failing` | Reads for a signal, a scope's logs or Grafana's annotations fail, so what they cover sees nothing |
| `llm_spend_limit` | The LLM provider says its spending limit or credit is spent ([triage](triage.md#a-spent-spending-limit)) |
| `llm_failing` | LLM requests fail |
| `triage_behind` | A candidate has waited half an hour past its time for triage |
| `notifications_unsent` | Notifications couldn't be sent to Alertmanager, and are tried again each evaluation |
| `annotations_unwritten` | Grafana didn't take the latest write of some annotations, which are tried again for an hour |
| `annotations_off` | Grafana refused the annotations credential, so annotations are off until a restart |
| `classification_behind` | A new log template has waited an hour for the classifier |
| `signal_skipped` | A signal is skipped because the check for its metric failed, or a custom signal because its `requires` has no series |
| `plain_credential` | A credential goes over plain HTTP to a host that may be beyond your network |
| `memory_high` | The heap left after a collection is over 80% of the memory limit ([memory](operations.md#memory)) |
| `metricml_slow` | The learned models took more than half the evaluation interval, ten evaluations in a row |
| `metricml_push_silent` | The learned models have taken no pushed sample for 5 minutes |
| `metricml_backfill_failing` | Reads of new series' history fail |
| `metricml_backfill_behind` | A new series has waited for its history an hour longer than the backfill's pace accounts for |
| `traces_off` | Tempo answers no TraceQL metrics for the trace detector's query, so new kinds of error in traces aren't looked for |

## Serving it

`server.web_ui: true` turns it on, at the root of Detective's address: `/metrics` stays the metrics, `/api/` the API,
`/healthz` the health check, and every other path is the UI. Serve it at the root of its own host, such as
`https://detective.example.com/`; a path prefix isn't supported. A reverse proxy needs no special configuration for
it: pass everything to Detective.

The live displays' stream needs the proxy not to buffer it: Detective's `X-Accel-Buffering: no` turns nginx's
buffering off for it, and an event at least every 15 seconds keeps it inside nginx's default 60-second read timeout. A
proxy that buffers responses otherwise needs buffering off for `/api/metricml/stream`; without that, the displays
poll.

A request's headers must come within 10 seconds and its body within 30; a connection idle for two minutes is closed.
Responses have no time limit, so the live displays' streams can last.

## Links into Grafana

With `sources.grafana` configured, each signal in a finding links to Grafana's Explore, from an hour before it to half
an hour after it ended: its query narrowed to the signal's own series, and for a log signal its entity's log streams.
The finding's trace ID links to the `tempo` datasource, when Detective's tracing is on; if Detective sends its traces
to another Tempo than `sources.tempo`, name that one's datasource in `links.datasource_uids.tempo`. Links open where
`sources.grafana.links` says, by default the Grafana and org that Detective's API token uses:

```yaml
sources:
  grafana:
    url: http://grafana:3000             # where Detective reaches Grafana's API
    links:
      url: https://grafana.example.com   # where browsers reach it; default: url
      org_id: 2                          # the org links open in; default: the org of Detective's token
      datasource_uids: { prometheus: prom-uid, loki: loki-uid, tempo: tempo-uid }
```

Each source's datasource comes from `links.datasource_uids`. When links open in the API's org, it can also come from
`datasource_uids`, from the datasource the source is proxied through, or from the datasource whose URL is the
source's. The token can't see another org's datasources, so links into another org need `links.datasource_uids`.
Detective looks them up at start and logs what it found, and `detective check` reports each one. A source without a
datasource gets no links.

## Authentication

The UI has no users, sessions or login of its own: it uses the same `server.auth` and client certificates as the API.
Anyone who reaches it can read findings, including the redacted evidence and the LLM's transcripts, give feedback and
change log levels. Like Loki and Mimir, Detective expects you to put it behind authentication you choose when it's
reachable beyond a trusted network.

**Without `server.auth`,** Detective trusts everyone who reaches its port: they can read findings, give feedback,
change log levels and, with the learned models, push series. It answers only requests addressed to its own names, so a
web page someone on that network opens can't reach it through their browser: a page can point a name of its own at
Detective's address after it loads (DNS rebinding), but its requests still carry that name. A request to another name
gets a 403 and counts as `unknown host`, with a WARN, `unknown hosts`, at most once a minute naming the last one. If
people or Prometheus reach Detective by a name it doesn't know, add the name to
[`server.allowed_hosts`](configuration.md#server). Anything reachable beyond a trusted network needs `server.auth` and
TLS, or an authenticating reverse proxy.

**Refusals:** `detective_auth_refused_total{reason}` counts the requests refused for their credential: `no credential`,
`wrong credential` or `no client certificate`. While wrong credentials keep coming, a WARN, `wrong credentials`, says
how many at most once a minute. Detective doesn't slow down guessing; a reverse proxy in front can.

| `server` setting | The web UI |
|---|---|
| No `auth` | Open to anyone who reaches its port, by its own names. Fine on a trusted network; otherwise, put an authenticating reverse proxy in front |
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

To leave `/metrics` to your scraper without the password, add a `location = /metrics` without `auth_basic`,
restricted to the scraper's address.

The UI sends a strict Content Security Policy. Feedback is accepted only as JSON, which a page from another origin
can't send without a CORS preflight that Detective never answers, so no other site can use a browser's stored
credentials to give feedback.

## The API

The web UI is a client of Detective's HTTP API, which scripts can use too, with the same authentication. The
[API reference](api.md) lists every endpoint, its parameters and what it returns.
