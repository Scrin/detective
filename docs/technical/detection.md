# Detection

Detection is the deterministic part: detectors read the metrics store, Loki and Tempo every minute and open a signal
when a series does something it usually doesn't, or a service fails in a way it hasn't lately. A signal is a clue, not a finding; [correlation](correlation.md) groups
signals into candidates, and [triage](triage.md) judges those.

## Metrics

A shipped catalogue of PromQL ([node_exporter](https://github.com/prometheus/node_exporter),
[cAdvisor](https://github.com/google/cadvisor), kubelet,
[kube-state-metrics](https://github.com/kubernetes/kube-state-metrics), span metrics as
[Tempo's metrics-generator](https://grafana.com/docs/tempo/latest/metrics-from-traces/span-metrics/span-metrics-metrics-generator/)
names them, the telemetry pipeline's own metrics) feeds six detectors:

- deviation from the usual range at this time of day;
- level shifts;
- forecasts of disks, memory and volumes filling;
- absence;
- crash loops;
- health of the hosts and of the telemetry pipeline, such as memory pressure and remote-write lag.

Baselines come from the metrics store's own history, so detection works from the first day. A signal whose metric has no
series is skipped, and checked again every 10 minutes; [`detect.disable`](configuration.md#detect) turns one off, and
[`custom_signals`](configuration.md#custom_signals) adds your own, in PromQL or LogQL, or replaces a shipped one. The
configuration reference lists [the shipped signals](configuration.md#the-shipped-signals).

### The detectors

The [configuration reference](configuration.md#custom_signals) lists the detectors a signal can use. The finer points:

- **Deviation:** a value far outside its usual range at this time of day, that isn't a level the series has kept since
  its last deviation began: a level reported once isn't reported again at every hour the usual range is narrower. One
  that lasts six hours is taken as the series' new level, and reported again once twice as far past the usual range as
  it went on average, such as a leak that keeps growing.
- **Saturation:** the value is forecast to reach its `limit` within `detect.horizon`, by a line fitted over the last 6
  or 24 hours; or within the hour, by a line over the last hour, so a fill in minutes is caught. It must still be
  rising: over the last quarter of that time at half the line's pace or more, unless it's at `limit` already. A single
  jump, such as a deploy's images, fits a line half a window later, but isn't a fill; the price is that a disk filling
  in a few big jumps hours apart is seen later, or only once it's full. Its signal stays open while the value is at
  `limit` (within 1%), though no longer rising; a value already at `limit` and flat opens none, as a volume kept full
  on purpose isn't filling. A forecast to full within `detect.critical_within` is critical on its own evidence.
- **Restart:** something restarted 3 times within 30 minutes, a crash loop; a single restart is recorded as a change.
- **Version and reload** record changes rather than raising signals.
- **Health:** the query itself says what's wrong, and any value it gives counts. `scrape_failing` leaves out samples
  older than two of the target's own scrape intervals: a target that goes away right after a failed scrape can leave a
  0 that the store repeats for five minutes. `node_memory_pressure` says a host is short of memory while it is, however
  much is in use; it doesn't foresee it.

### Custom signals

A custom signal is a PromQL or LogQL query in the shipped catalogue's schema, with the detectors that watch it. Its
`requires` names a metric that shows the signal applies: the one its query reads or, when that one appears only with
its first event (a counter with labels, such as discards by reason), one the component always has, such as its
`build_info`. The signal is skipped, and says why, while it has no series; Detective checks again every 10 minutes,
and at each evaluation when the check itself failed. One with a shipped signal's name replaces it.

## Logs

For the [log scopes](configuration.md#scopes) you list, each whole streams or, with filters, [only some of their
lines](configuration.md#only-the-error-lines):

- volume per entity, through the same detectors;
- a template miner ([Drain](https://doi.org/10.1109/ICWS.2017.13)) that flags error messages never seen before and
  error templates far above their usual rate;
- curated signatures, such as a full disk, I/O errors and the OOM killer. Some are failures in themselves, and an
  anomaly with one is at least `warning` ([verification](verification.md)).

Colours that programs write for a terminal are dropped from the lines first.

The LLM classifies each new log template once, as `error`, `warning`, `info` or `debug`, in batches, so the template
detectors know which ones are errors; see [Triage](triage.md#classifying-log-templates).

## Traces

With [`sources.tempo`](configuration.md#sources), a detector looks for new kinds of error: a service failing in a way
it hasn't in the last [`detect.traces.known_days`](configuration.md#detect) (7). Span metrics' error share tells
how much fails; this tells when something fails that didn't before, however little.

- **What it counts:** each evaluation, one TraceQL metrics query counts the error spans where failures start, those
  with no error span below them (`{ status = error } !<< { status = error }`), by service and the traces source's
  other entity attributes, span name and status message. One failure marks its callers too; counting only where it
  starts makes it one pattern rather than a chain of parents.
- **Patterns:** names and messages are reduced as log lines are: numbers, IDs and addresses masked, and what your
  [`mask_patterns`](configuration.md#redact) match, so an ID doesn't make a new pattern. A path in a message, mostly a
  file's, is masked whole. A path in a span name says which operation failed, so it's kept, but for the IDs, long
  opaque segments and names of files and hosts in it, which all become `<*>`: `GET /orders/<*>/items` and
  `GET /payments` are two patterns, and an order's number and its UUID make one. A pattern is the service and the
  message, or the span name when the message is empty: one cause on many operations, such as a 401 on every endpoint,
  is one pattern.
- **A new pattern** makes a `trace` signal, "new error on checkout: `POST /pay` failing with `gateway timeout`", with
  how many error spans it had and when, and up to three example traces, from the query's exemplars or a search. It's
  logged at INFO (`trace error new`), and ends `close_after` (30 minutes) after the pattern's last error span. A known
  pattern makes nothing: span metrics' `span_errors` covers rates.
- **It only joins,** at first: most new patterns fail for a minute and never again, such as a cancelled request or a
  service restarting, so a trace signal joins other detectors' candidates as evidence and opens none.
- **One that lasts may open a candidate,** with [`detect.traces.open.enabled`](configuration.md#detect), off by default:
  a pattern that has failed in at least `min_minutes` (5) separate minutes and still fails `sustained_for` (15 minutes)
  after it began. The size of a burst doesn't count. This finds what no other signal may: a failure in a service with
  few requests, or in a job that no request waits for, which `span_errors` leaves out.
  - Several of one service make one candidate, as [correlation](correlation.md) puts them together, open until the last
    of them ends: an upstream that goes down fails many operations at once.
  - At most `max_per_day` (3) get to in 24 hours, counted across restarts; past that they only join. A pattern that
    lasts while another of its service has a candidate open doesn't count.
  - An error that lasts is logged at INFO (`trace error lasting`) and counted in
    [`detective_trace_errors_lasting_total`](metrics.md), also with the rule off: see what it would open before you turn
    it on.
- **What it knows** is kept in the store with the rest of the state, so a restart carries on and the days known may be
  longer than Tempo keeps traces. It includes the signals open, and how far the error spans have been read: an
  evaluation goes on from there, so what failed while Detective restarted, or while Tempo didn't answer, is read
  afterwards, up to an hour back. A first start reads the days Tempo holds before any pattern is new; if that fails, it
  learns for a day first, restarts included. Detective's own service is watched like any other;
  [`ignore_services`](configuration.md#detect) leaves one out.
- **It needs TraceQL metrics** in Tempo (the metrics-generator's local-blocks processor) and its structural
  operators; without them it stays off, and the Status page says so ([compatibility](compatibility.md)).

## Changes

Restarts, version and image changes, configuration reloads and Grafana annotations are attached to the candidates
around them, so triage sees what changed just before a problem and while it lasts.

## Learned models (experimental)

With `metricml.enabled`, a third kind of detector learns models of every series Prometheus pushes to Detective, and
its signals join the others' candidates. See [Learned models](learned-models.md).

## Alerts

With `alerts.enabled`, the alerts Alertmanager sends Detective's webhook are signals too, detector `alert`: an alert
joins the candidate open on its entity, or opens one. See [Investigating alerts](alerts.md).

## Settings

The [`detect`](configuration.md#detect) section: the evaluation interval, how far behind real time to evaluate, how
many days of baseline, how far a value must stray, how long a signal must last, the forecast's horizon. The
[`entities`](configuration.md#entities) section says which labels name a workload, a host and a group.
