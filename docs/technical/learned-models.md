# Learned models of metric series (experimental)

The catalogue's detectors watch the metrics someone chose in advance. The learned models watch every series you send
them: each series gets a ring of small models of how it has behaved lately, after
[Netdata's machine learning](https://github.com/netdata/netdata/blob/master/src/ml/README.md), and a series that stops
behaving as it has is anomalous. They're off by default.

## What experimental means

The learned models, their push endpoint (`POST /api/v1/write`), the web UI's Metric ML page, `/showcase` and
`detective metricml replay` are experimental: their settings, signals, API and saved state may change in any 0.x
release, and a release's notes say how. Three of their settings have already gone (`metricml.selectors`,
`metricml.warm_start` and `metricml.push.enabled`); a configuration that still has one fails with a message saying
what replaced it.

## How it works

- **[Push](#push):** Prometheus sends the series with `remote_write` as it scrapes them; every series it sends is
  modelled, up to `metricml.push.max_series`, so you choose them with `write_relabel_configs`.
- **Models:** each series keeps a ring of small [k-means](https://en.wikipedia.org/wiki/K-means_clustering) models of
  its shape, one trained every three hours on the last six, at a time of its own in the three hours so the series
  don't all train at once, and a check of its usual range. A sample is unusual in shape when every model finds it far
  from what it learned, and out of range when it's outside every model's range.
- **What's modelled:** a gauge's value; a counter's rate; a histogram's or summary's mean, its `_sum` over its
  `_count`; and a timestamp, named like `*_timestamp_seconds` or `last_seen`, as its age, the seconds since it. An age
  is out of range only for being older than its models saw: a younger one means a more recent refresh, as when a
  restart refreshes them all at once. A timestamp not refreshed in its models' span isn't judged by its range at all,
  as its age grows past every one. An age under two steps (two minutes, at Prometheus's usual interval) reads as 0:
  it's taken against the step a sample is placed on, so for a timestamp taken at each scrape, such as a host's clock,
  it only says when in the minute the scrape was, which moves when the other replica of an HA pair takes over. Older
  ages, a timestamp minutes stale, are modelled as they are.
- **[History](#history-for-new-series):** a series new to Detective has its history read from the metrics store once,
  in a paced queue, so it's scored within minutes rather than learning for days.
- **[Signals](#signals):** an entity's anomalous series of one metric family make a `metricml` signal, which joins
  other detectors' candidates and, when it's broad or lasting enough, opens one of its own.
- **[Restarts](#restarts):** the models are saved in the store, and a start restores them, reading no history.
- **[Forgetting](#forgetting):** a series that has stopped sending is let go after `metricml.forget_after`, and the
  models hold at most `max_series` series.
- **Memory:** about 8 KB a series; [Operations](operations.md#memory) has the sizing.

## Push

Prometheus sends the samples as it scrapes them, so the models query the metrics store only for new series' history, and
score each sample as it comes: the LED wall and the jury move with every request, every few seconds. Add a
[`remote_write`](https://prometheus.io/docs/prometheus/latest/configuration/configuration/#remote_write) to the
Prometheus servers that scrape the series, pointing at Detective's server with its credential. Every series it sends is
modelled, up to [`metricml.push.max_series`](configuration.md#metricml), so choose them there, with
[`write_relabel_configs`](https://prometheus.io/docs/prometheus/latest/configuration/configuration/#relabel_config);
leave out histograms' buckets, which the models don't use:

```yaml
remote_write:
  - url: https://detective.example.com/api/v1/write
    authorization: { credentials_file: /etc/prometheus/detective_push_token }   # server.push_auth's token
    write_relabel_configs:
      - source_labels: [job]
        regex: node-exporter|docker-stats
        action: keep
      - source_labels: [__name__]
        regex: .+_bucket
        action: drop
```

**Who may push.** Give the Prometheus servers a credential of their own that can only push,
[`server.push_auth`](configuration.md#server): `server.auth`'s pushes too, but it also reads findings, gives
feedback and changes log levels, which a Prometheus configuration shouldn't hold. Without either, or client
certificates, anyone who reaches Detective's port can push: keep it on a trusted network, or behind a reverse proxy
that authenticates Prometheus. `detective run` and `detective check` say how push is protected. Pushes are trusted as they come: anyone who can push can send a real series' samples, or
send as a replica of a cluster, and once the elected replica has been silent for `push.failover`, or when a cluster
has none, the first replica heard is taken, so a sender that keeps pushing as one keeps the real replicas' samples
out. Give push only to the Prometheus servers that send it.

**How samples are taken:**

- Each sample is dated to the step at or after its scrape, as a range query reads it. Signals step once an evaluation,
  at the newest step.
- A histogram's or summary's `_sum` waits a few seconds for its `_count` of the same scrape, which Prometheus sends
  separately, and the two become their mean.
- **HA pairs:** with `push.cluster_label` and `push.replica_label`, one replica's samples of each cluster are taken,
  and the replica label is left out of the series, as the metrics store's HA deduplication leaves it out. Once the
  taken replica has been silent for longer than `push.failover`, the next replica to send is taken instead, and what
  that one sent in the meantime is lost, as in the metrics store's HA deduplication. Without a replica label, every
  replica's series are taken as series of their own.
- **Across restarts:** each cluster's replica is saved with the models, and a start keeps it: the replicas scrape at
  moments of their own, so taking the other would shift every series that depends on when it's read, such as an
  uptime or a counter's rate, all at once. The saved replica keeps its cluster if it sends within `push.failover` of
  the cluster's first push after the start, however long the start took; until then the other's samples are refused.
  If it doesn't, the other takes over as from a silent replica (`detective_metricml_push_failovers_total`). The start's
  `learned models set up` line says how many clusters' replicas it kept (`replicas_kept`).
- **Failover:** make `push.failover` longer than a replica's longest silence between requests: with a scrape interval of
  a minute, and only some series sent, that can be most of a minute. Shorter, the replicas take turns, and as they
  scrape at different moments, a counter's rate jumps at each turn. The metrics store's own HA failover timeout, such as
  Mimir's
  [`ha_tracker_failover_timeout`](https://grafana.com/docs/mimir/latest/configure/configure-high-availability-deduplication/),
  is a good value.
- **The cap:** a series silent for 15 minutes leaves room under `push.max_series` for another; over it, new series are
  counted (`detective_metricml_push_samples_total{result="over_cap"}`), not taken.
- Native histograms and exemplars aren't used; metric metadata is read once at a start, to type the series.

**Limits.** Requests are [`remote_write` 1.0](https://prometheus.io/docs/specs/prw/remote_write_spec/) (Prometheus's
default), up to 10 MB as sent and 64 MB decoded, 100,000
series with samples, 500,000 samples and 256 labels a series; a larger one gets a 413, which Prometheus doesn't send
again: lower `max_samples_per_send` in its `queue_config`.

- Eight bodies are read at once and two decode; others wait a few seconds, then get a 503, which Prometheus sends
  again; so does a request while Detective starts or stops. A body that doesn't come whole within 30 seconds gets a
  408. A request when the learned models are off gets a 404, which Prometheus doesn't send again.
- A sample more than 10 minutes after the request or a day before it is left out, counted as `out_of_bounds`: a clock
  gone wrong, or a sender writing times in another unit.
- A series with more than 64 labels, or more than 4 KiB of label names and values, is left out, counted as
  `label_limit`; one without a metric name, or with an empty name or one that isn't UTF-8, as `invalid_name`.
- Names that aren't plain Prometheus names, such as OpenTelemetry's with dots, are taken, and quoted in the queries
  Detective writes of them, as Prometheus 3 reads them.

## History for new series

A series new to Detective, one no start restored, such as one Prometheus has just been told to send, has its history
read from the metrics store once, [`metricml.backfill`](configuration.md#metricml) of it (54 hours by default, which
trains most of a ring of 18 models, one every 3 hours), through the `prometheus` backend's connection.

- Its first pushed sample queues it, in the background, with a query for its metric family, `job` and `instance` that
  its neighbours queued meanwhile share. A query reads up to a day of the group's history, less for a large group, so
  a response holds at most some 500,000 points.
- The queries go one at a time, paced to `metricml.backfill_rate` points and `metricml.backfill_query_rate` queries a
  second, so a million new series at once are a steady trickle to the metrics store rather than a burst. 54 hours at a
  minute's step is 3,241 points a series, so the default 100,000 points a second reads some 30 series a second: a
  million new series take about 9 hours. A group of a few series is read in 3 queries, so the default 2 queries a
  second reads some 40 small groups a minute. Lower either if the metrics store feels the reads.
- The history trains models aside, as the pushes would have, and the series takes them, its training window and the
  time it was first seen, so it's scored from its next sample.
- Until then it learns from its pushes, as does a series the metrics store doesn't have, or has with nothing to learn
  from, such as a summary's quantile that is NaN throughout: scored once it has models of its own, about 70 minutes
  after its first sample, its ring full in two days. With `backfill: 0`, every new series learns this way.
- Its first three models train on all it sent, as a young model finds much of what it hasn't seen yet unusual; from
  then on, training leaves out the spans the models found anomalous.
- Either way the series is saved, so a restart restores it rather than reading it again. A read that
  fails is tried again a minute later, then two, and up to half an hour apart. The reads count with Detective's others
  (`detective_queries_total{backend="prometheus"}`), as triage sees them.

## Signals

An entity's anomalous series of one metric family make a `metricml` signal. It starts as one that only joins other
detectors' candidates, as evidence, and draws no other signal into them; it's promoted to open a candidate of its own
when its family also meets the `open` conditions. Triage sees the series against the range its models saw,
and the values over time of the one furthest from usual ([Triage](triage.md#the-evidence-pack)).

- **The conditions** (`metricml.join` and `metricml.open`): a share of the family's scored series on the entity
  anomalous at once, and at least so many of them; or one series anomalous long enough, far enough beyond its models'
  tolerance, and seen long enough (constant series never make a signal on their own); held for a while, so short flaps
  make none. A signal ends once its family hasn't met the `join` conditions for `close_after`.
- **The daily cap:** at most `metricml.max_candidates_per_day` signals are promoted to open candidates in 24 hours. It
  counts signals, not candidates: one event that makes several families' signals on one entity at once, such as a
  filesystem's free, available and size bytes, takes one each, though they end up in one candidate. Over it, they only
  join others (`detective_metricml_signals_total{tier="capped"}`). A restart carries on where the cap stood, saved with
  each checkpoint: the last day's promotions still count, a signal promoted before it is still promoted, and one the
  cap held back still waits.
- **Families that only join** (`metricml.join_only`): by default the Go runtime's internals, `go_gc_.*`,
  `go_memstats_.*` and `go_sched_.*`, which every Go program exports and which shift with its garbage collector. Their
  signals join other detectors' candidates as evidence, but they're never promoted, and don't count against the cap
  (`detective_metricml_signals_total{tier="join_only"}`). `go_goroutines` and `go_threads` aren't among them: their
  growth can be a leak. The patterns are regular expressions on the family's whole name; an empty list lets every
  family open candidates.
- **After a change:** a signal that began within 15 minutes after a change Detective recorded on its entity (a
  restart, a new version, a reload), or up to 5 minutes before one, as a restart is seen at the scrape after it, isn't
  promoted: the change explains it, as a deploy's restart shifts its workload's memory and rates
  (`detective_metricml_signals_total{tier="change"}`). The change must be on the signal's own workload or group, or on
  its host alone; another container's restart on the same host, or a Grafana annotation without an entity, doesn't
  count. Its signal still joins the candidates around the change, which carry the change itself. Changes are kept for
  two hours, and for longer when `metricml.open`'s `sustained_for` and `hold` take longer, so the change is still known
  when the signal would be promoted.
- **Habitual families:** a family whose signals were active on an entity on `metricml.habitual_days` (4) of the 7 days
  before is habitual there: anomalous that often, it's part of the entity's ordinary life, such as a cache that gives
  memory back whenever something takes it. Its signals there still join other detectors' candidates, as evidence, and
  say how habitual the family is; they're never promoted, and don't count against the cap
  (`detective_metricml_signals_total{tier="habitual"}`). The family is judged per entity, so it may be habitual on one
  host and not another, and it stops being habitual once it calms down. Nothing is left out of the models. The days
  are saved with the cap, so a restart carries them over; a new routine takes about four days to become habitual.
- **Held back for good:** a signal held back as its family only joins, as it followed a change or as its family is
  habitual stays join-only until it ends; the cap's state saves it, so a restart doesn't promote it either.
- **In the log:** each signal is logged at INFO as it opens (`signal`, with its tier, and `habitual_days` when its
  family is habitual), and so is each kept from being promoted (`signal not promoted`, with the `reason`: `capped`,
  `habitual`, `join_only` or `change`, the last with the change's `change_kind`, `change_name`, `change_at` and
  `change_entity`). The ID names the family and the entity, so the log says which families are habitual where, and
  what their signals were.
- **Anomalous spans:** the spans each series was anomalous in stay in the store for `metricml.keep_intervals`, for its
  page in the web UI, which shows the last 7 days: older ones serve nothing there. They're deleted at start and once a
  day. On a calm stack a series has about one a day, some 600 bytes with its indexes: at the default, some 4 KB a
  series, 100 MB for 25,000 series.

## Restarts

The models are saved in the store every 10 minutes and at a stop, and a start restores them, reading no history. A
stop also saves where each series stands, its last values and its state, and refuses pushes from then on, so
Prometheus keeps them; the next start puts the series back where they stood, and Prometheus sends what it kept, so no
series misses a beat. Each HA cluster's replica is saved with every checkpoint, and a start keeps taking it
([HA pairs](#push)). After a crash the series start their run again at their next sample, unscored for about 9
minutes. The window of values a series trains on isn't saved, so after a start it learns from what came since: a
series whose turn to train comes before its window holds an hour's values again keeps its models and waits for its
next turn, three hours on.

A start restores the states saved within the last 54 hours, the span of a ring of models, and deletes older ones. A
series is saved whenever it trains, and one that doesn't, such as an idle endpoint's mean or a quantile that's NaN, is
saved again every 6 hours, so a start after a stop of up to two days restores every series. After a longer stop, the
backfill reads their history again, as it does for a new series.

## Forgetting

A series that sends nothing for [`metricml.forget_after`](configuration.md#metricml), while the rest of its data comes,
is let go, with its models, memory and saved state. Until then a series that comes back, such as a machine off
overnight, scores again at once; after, it's a new series, and the backfill reads its history again.

- **Only time data comes counts:** while Detective is stopped, nothing reaches it, or an HA cluster sends nothing for
  15 minutes or more, no series grows more silent, so an outage doesn't let go of every series at once.
- **A cluster that's gone:** one that sends nothing for a week, or `forget_after` if longer, while the rest send is
  gone, as a cluster shut down is, and all its series with it. A shorter outage of one site keeps its models, which
  matters most for series with no history in the metrics store, which can only learn again from their pushes.
- **Churn:** where series are replaced, such as containers recreated, the models hold the last `forget_after` of them
  besides those sending, up to `push.max_series` in all. When the models hold more, those that have sent nothing
  longest, at least 15 minutes, are let go before `forget_after`, down to 95% of it
  (`detective_metricml_forgotten_series_total{reason="full"}`), so a churn of series can't outgrow it.

## Watching it

The Status page has a card of the models' numbers. Its problems say when push has taken nothing for 5 minutes, when
the models take more than half the evaluation interval, when the backfill's reads fail, and when a new series has
waited for its history an hour longer than reading the queue at `metricml.backfill_rate` and `backfill_query_rate`
takes. The shipped rules alert on the first three (`DetectiveMetricMLPushSilent`, `DetectiveMetricMLSlow`,
`DetectiveMetricMLBackfillFailing`), and on signals held back by the daily cap (`DetectiveMetricMLCapHit`).

## The Metric ML page

With `metricml.enabled`, the Metric ML page shows the learned models:

- how many series and models there are and what state they're in;
- charts of the last 24 hours of their numbers (the charts start again when Detective restarts);
- each job and family's share of unusual samples and the candidates its signals took part in over the last 7 days,
  with their findings' feedback;
- the series anomalous now.

Each series has a page of its own: its values against its usual range, when it was anomalous, and its models with what
each learned. A `metricml` signal on a candidate or finding lists its worst series, each with the hour before as the
models saw it, against its usual range, and a link to its page; that hour is stored with the candidate, so it stays
after the series moves on.

## The live displays

`/showcase` shows the learned models live, full screen for a TV or a spare tab; the Metric ML page's Displays tab has
its wall and jury, with the same controls.

![The showcase: the LED wall of 3,000 synthetic series grouped by job, a few lit, and the jury of one series' 18 models finding its newest sample unusual in shape](../images/showcase.png)

**The LED wall** has a pixel for every modelled series, in groups, each a panel, then by job and family, calm pixels
in their job's colour.

- **Groups:** the groups are each job's series at first; the wall's controls group them by another label instead, from
  those most series carry, such as host, or not at all, as one panel of every series, and show only the groups picked,
  the series without the label one group of their own.
- **The address** keeps the choice (`group`, and `only` once for each group shown, up to 1,000), so a TV can open
  straight to it; the jury's autopilot and the ticker keep to the series shown.
- **Lights:** a pixel lights amber to red when its newest sample is unusual in shape, magenta when it's outside its
  usual range, and fades over a couple of minutes after.
- **Signals:** a group with an open `metricml` signal is outlined; when the signal opens, a ring spreads out from its
  panel once and a banner names the family and entity it's about, with how many of their series are lit.

**The jury** shows one series' models judging its newest sample in two ways: its shape, how it moves, as a wedge each
against the model's bar, and its level, its value, as a lamp each on the rim that lights outside the model's range.

- A step to a new value that then stays flat lights every lamp but passes no bar: an anomaly in level, not shape.
- Under the fan, a strip colours its newest samples by the check that found them unusual, and a chart draws the
  series' last six hours against every model's range, so a value outside them all shows as a line clear of every
  band.
- "How it decides" on the jury, and on each series' page, explains it.

**The autopilot** moves, at most every 15 seconds, to the series the newest samples lit, one that has just lit before
one lit a while, and stays on it while it's lit; when that goes calm, it moves to the hottest lit series it hasn't
shown lately, and with none lit it tours calm ones. A click on the wall pins one; it stays pinned, by its series key,
when new series lay the wall out again. A case log lists the autopilot's last picks with why it picked each and what
the jury found; a click pins one.

**Names:** each series is named by the labels that tell it from its family's other series on its entity, such as a
sensor's name or a home automation entity's friendly name: under its family in the jury, in the wall's caption and the
case log, and in the wall's hover card once the pointer rests on a light a moment, which reads it from
`/api/metricml/pixel`. A `metricml` signal about one series names it the same way.

**Motion:**

- The crosshair glides to the jury's new series, and the other series of its family on its entity, the ones a
  `metricml` signal would be about, are outlined, the lit ones pulsing.
- On a new series, the jury's bars open from the hub one after another, the lamps light after them and the chart draws
  the line in from the left; on a new sample, the bars and lamps ease to their new values and the line slides along.
- The ticker counts to its new numbers and gives the samples scored a minute, measured in the browser, with the last
  ten minutes' as a line.
- The motion is short and plays once; with the system's reduced motion setting, nothing moves but the lights.

**How it's fed:** the wall and the jury come over a
[Server-Sent Events](https://developer.mozilla.org/en-US/docs/Web/API/Server-sent_events) stream,
`/api/metricml/stream`, as the models change: up to ten times a second, fewer when reading a frame takes long, as with
very many series; after a whole frame, only the pixels that changed. Where the stream can't get through, or 32 are open
already, they poll `/api/metricml/wall` and `/api/metricml/jury` every few seconds instead, and try the stream again
every two minutes. The other pages poll `/api/metricml` and `/api/metricml/series`. All of them read the models as they
stand, so nobody watching costs nothing; the wall's order for each way of grouping it is kept until new series come, for
the 16 used last. A reverse proxy must not buffer the stream ([Web UI](web-ui.md#serving-it)).

## Replaying history

`detective metricml replay` runs learned models of the series `-select` picks over history (`-from`, `-to`), as
[Netdata's ML](https://github.com/netdata/netdata/blob/master/src/ml/README.md) does: a ring of small k-means models per
series and a check of its usual range. It reports how often each job's and family's series flag, the signals a day it
would raise at a few thresholds, and whether the store's labelled findings (or `-findings`, a file of them) and the
metrics store's alerts had a signal on their host. `-rollup` compares several settings in one run; `-cache` keeps what
it read, for reruns that query nothing; `-pace` (default `0.5`) is the most of the metrics store's time its queries
take, as for a [backtest](tuning.md#the-load-a-replay-puts-on-the-stack). It only reads. Live, `detective run` runs the same models with
`metricml.enabled`, on every series Prometheus's `remote_write` sends to `/api/v1/write`, as they're scraped.

## Settings

The [`metricml`](configuration.md#metricml) section: turning it on, push (HA pairs, the series cap, failover), the
backfill's pace, the `join` and `open` conditions, the daily cap, how long anomalous spans are kept, and
`forget_after`. Its metrics are in the [metrics reference](metrics.md#metric-ml), and the shipped alert rules and
dashboard cover it.
