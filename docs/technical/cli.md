# Commands

`detective` is one binary with a command for each job. The image runs `detective run` by default.

| Command | What it does |
|---|---|
| `detective run` | Watches the stack: evaluates every detector each minute, groups related signals into candidates with the changes around them, has the LLM triage them, verifies the verdicts, stores the findings, shows them as Grafana annotations and, outside shadow mode, notifies through Alertmanager. Serves `/healthz`, `/metrics`, the API at `/api`, and the [web UI](web-ui.md) when it's turned on. |
| `detective backtest` | Runs the same detectors over history (`-from`, `-to`) and reports the candidates they would have raised, per day. `-triage N` also triages N of them with the LLM, each as it looked when it opened, `-parallel` of them at once. `-alerts` replays the alerts the metrics store's `ALERTS` series say fired, as the [webhook](alerts.md) would have taken them, lists the candidate each joined or opened, and has `-triage` judge the candidates holding them. Use it to tune before running live ([Tuning](tuning.md)). `-pace` and `-cache` keep its load on the stack down ([Tuning](tuning.md#the-load-a-replay-puts-on-the-stack)). |
| `detective investigate` | Asks the LLM what happened to something over a time window, such as `-entity host=web1 -from "2026-11-05 14:00" "why was it slow?"`. It starts from what Detective stored and uses the same read-only tools as triage. |
| `detective findings` | Lists recent findings: verdict, severity, whether they were notified, and their feedback. `-show ID` prints one in full, with the evidence the LLM saw and what the [verifier](verification.md) dropped. |
| `detective feedback` | Records a finding as `useful`, `noise` or `wrong-cause`, with an optional note ([feedback](notifications.md#feedback)). The web UI does the same. Triage of the same problem later, the same signal on the same thing by any detector, sees the label and the note, [masked](redaction.md) like all the LLM gets; `noise` on a finding that notified resolves its alert at `detective run`'s next evaluation. |
| `detective rules` | Lists the [suppression rules](notifications.md#suppression-rules) with what each held back in the last 30 days, and the rules people's noise feedback suggests, as YAML to add to the configuration. `-suggest` prints only that YAML. The web UI's Rules page shows the same. |
| `detective eval` | Judges the labelled findings again with other models, endpoints or prompts, and scores each against the labels. See [Comparing models and prompts](tuning.md#comparing-models-and-prompts). With `-live`, `-pace` and `-cache` work as for `backtest`. |
| `detective metricml replay` | Experimental: runs learned models of the series `-select` picks over history (`-from`, `-to`). See [Learned models](learned-models.md#replaying-history). `-pace` works as for `backtest`. |
| `detective serve` | Serves the API and, with `-web-ui`, the web UI over a store (`-store`, by default `store.url`), without watching anything: for browsing a copy of a store, and for [developing the UI](development.md#the-web-ui). |
| `detective check` | Connects to the store and every configured backend and reports each step: DNS, TCP, TLS, client certificate, authentication, API path; for the store, its version and whether Detective's tables are there or can be. Then probes optional features (Loki patterns, span metrics, TraceQL metrics), history depth, scrape interval, Grafana datasources and permissions, and which Alertmanager receiver each severity would reach ([compatibility](compatibility.md)). Exits non-zero on any failure. |
| `detective discover` | Lists the entities in Loki, the metrics store and Tempo, suggests an [`entities`](configuration.md#entities) configuration, and flags entities labelled differently across sources. |
| `detective probe` | Tests the LLM endpoint: plain answers, thinking and how to turn it off (`chat_template_kwargs`), what `reasoning_effort`'s low and high take, `response_format`, native tool calling, and what it reports of a request's usage (cached and reasoning tokens, a cost). Suggests [`llm.features`](configuration.md#llm). `-burst N` measures the real rate limit. |
| `detective healthcheck` | Asks a running Detective whether it's healthy; the image's `HEALTHCHECK` uses it, as there's no curl. |
| `detective inject` | Pushes a synthetic shop's logs, metrics and traces, with faults, to an OTLP endpoint: for demos and integration tests ([development](development.md)). |
| `detective version` | Prints the version. |

The commands that read the configuration take `-config` (default `detective.yaml`) and `-log-level`; `-h` lists each
command's flags.
