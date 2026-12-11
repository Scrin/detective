# Detection

Detection is the deterministic part: detectors read the metrics store and Loki every minute and open a signal when a
series does something it usually doesn't. A signal is a clue, not a finding; [correlation](correlation.md) groups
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
- pipeline health, including remote-write lag.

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
  or 24 hours; or within the hour, by a line over the last hour, so a fill in minutes is caught. Its signal stays open
  while the value is at `limit` (within 1%), though no longer rising; a value already at `limit` and flat opens none,
  as a volume kept full on purpose isn't filling. A forecast to full within `detect.critical_within` is critical on its
  own evidence.
- **Restart:** something restarted 3 times within 30 minutes, a crash loop; a single restart is recorded as a change.
- **Version and reload** record changes rather than raising signals.

### Custom signals

A custom signal is a PromQL or LogQL query in the shipped catalogue's schema, with the detectors that watch it. Its
`requires` names a metric that shows the signal applies: the one its query reads or, when that one appears only with
its first event (a counter with labels, such as discards by reason), one the component always has, such as its
`build_info`. The signal is skipped, and says why, while it has no series; Detective checks again every 10 minutes,
and at each evaluation when the check itself failed. One with a shipped signal's name replaces it.

## Logs

For the [log scopes](configuration.md#scopes) you list:

- volume per entity, through the same detectors;
- a template miner ([Drain](https://doi.org/10.1109/ICWS.2017.13)) that flags error messages never seen before and
  error templates far above their usual rate;
- curated signatures, such as a full disk, I/O errors and the OOM killer. Some are failures in themselves, and an
  anomaly with one is at least `warning` ([verification](verification.md)).

The LLM classifies each new log template once, as `error`, `warning`, `info` or `debug`, in batches, so the template
detectors know which ones are errors; see [Triage](triage.md#classifying-log-templates).

## Changes

Restarts, version and image changes, configuration reloads and Grafana annotations are attached to the candidates
that follow them, so triage sees what changed just before a problem.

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
