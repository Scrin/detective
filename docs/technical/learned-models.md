# Learned models of metric series (experimental)

The catalogue's detectors watch the metrics someone chose in advance. The learned models watch every series you send
them: each series gets a ring of small models of how it has behaved lately, after Netdata's machine learning, and a
series that stops behaving as it has is anomalous. They're off by default.

## What experimental means

The learned models, their push endpoint (`POST /api/v1/write`), the web UI's Metric ML page, `/showcase` and
`detective metricml replay` are experimental: their settings, signals, API and saved state may change in any 0.x
release, and a release's notes say how. Three of their settings have already gone (`metricml.selectors`,
`metricml.warm_start` and `metricml.push.enabled`); a configuration that still has one fails with a message saying
what replaced it.

## How it works

- **Push:** Prometheus sends the series with `remote_write` as it scrapes them; every series it sends is modelled, up
  to [`metricml.push.max_series`](configuration.md#metricml), so you choose them with `write_relabel_configs`. One
  replica of each HA pair is taken. The configuration reference's
  [Push with `remote_write`](configuration.md#push-with-remote_write) section has the details and limits.
- **Models:** each series keeps a ring of small k-means models of its shape, one trained every three hours on the last
  six, and a check of its usual range. A sample is unusual in shape when every model finds it far from what it
  learned, and out of range when it's outside every model's range.
- **History:** a series new to Detective has its history read from the metrics store once, in a paced queue, so it's
  scored within minutes rather than learning for days.
- **Signals:** an entity's anomalous series of one metric family make a `metricml` signal. It starts as one that only
  joins other detectors' candidates, as evidence, and draws no other signal into them; it's promoted to open a
  candidate of its own when its family also meets the `open` conditions, at most `max_candidates_per_day` signals a
  day. Triage sees the series against the range its models saw ([Triage](triage.md#the-evidence-pack)).
- **Restarts:** the models are saved in the store every 10 minutes and at a stop, and a start restores them, reading
  no history.
- **Forgetting:** a series that has sent nothing for `metricml.forget_after` while the rest of its data came is let
  go; the models hold at most `max_series` series, letting go of those quiet longest when more come.
- **Memory:** about 8 KB a series; the configuration reference's [Memory](configuration.md#memory) section has the
  sizing.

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

**How it's fed:** the wall and the jury come over a Server-Sent Events stream, `/api/metricml/stream`, as the models
change: up to ten times a second, fewer when reading a frame takes long, as with very many series; after a whole
frame, only the pixels that changed. Where the stream can't get through, or 32 are open already, they poll
`/api/metricml/wall` and `/api/metricml/jury` every few seconds instead, and try the stream again every two minutes.
The other pages poll `/api/metricml` and `/api/metricml/series`. All of them read the models as they stand, so nobody
watching costs nothing; the wall's order for each way of grouping it is kept until new series come, for the 16 used
last. A reverse proxy must not buffer the stream ([Web UI](web-ui.md#serving-it)).

## Replaying history

`detective metricml replay` runs learned models of the series `-select` picks over history (`-from`, `-to`), as
Netdata's ML does: a ring of small k-means models per series and a check of its usual range. It reports how often each
job's and family's series flag, the signals a day it would raise at a few thresholds, and whether the store's labelled
findings (or `-findings`, a file of them) and the metrics store's alerts had a signal on their host. `-rollup` compares
several settings in one run; `-cache` keeps what it read, for reruns that query nothing. It only reads. Live,
`detective run` runs the same models with `metricml.enabled`, on every series Prometheus's `remote_write` sends to
`/api/v1/write`, as they're scraped.

## Settings

The [`metricml`](configuration.md#metricml) section: turning it on, push (HA pairs, the series cap, failover), the
backfill's pace, the `join` and `open` conditions, the daily cap, how long anomalous spans are kept, and
`forget_after`. Its metrics are in the [metrics reference](metrics.md#metric-ml), and the shipped alert rules and
dashboard cover it.
