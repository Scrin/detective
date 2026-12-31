# Tuning

A new Detective finds more than you want at first: some signals don't suit your stack, and some problems aren't worth
anyone's attention. This page is the loop for getting it right: look at what it would have found, change the
signals, run it in shadow mode, label what it finds, and use the labels to hold back noise and to choose a model.

## What it would have found: `detective backtest`

`detective backtest` runs the same detectors over history (`-from`, `-to`, by default the last week) and reports the
candidates they would have raised, per day. `-triage N` also triages N of them with the LLM, spread over the period,
each as it looked when it opened; `-parallel M` has it judge M at once ([as in `eval`](#comparing-models-and-prompts)).
Ten to twenty candidates a day on a small stack is usual.

`-alerts` replays the alerts your Prometheus or Mimir rules fired, from the `ALERTS` series in the metrics store, as
the [alerts webhook](alerts.md) would have taken them: it lists each with the candidate it joined or opened, and with
`-triage N` judges the candidates holding alerts, when the live loop would have judged them with all their alerts,
whose verdicts are what their enrichments would have said. The alerts get their rules' annotations from the metrics
store's rules API, as `ALERTS` has labels only ([Alerts](alerts.md#setting-it-up)). Grafana's own alerts aren't in
`ALERTS`.

### The load a replay puts on the stack

A backtest reads the whole period from your stack. A week on a small stack is some 5,000 requests to Loki, reading
several million log lines, and a thousand to the metrics store; Loki splits each request into many subqueries, and a
Loki that traces its own work sends Tempo spans for each of them. With the [trace detector](detection.md#traces) on,
it also reads Tempo, eight requests a day of the period and as many for the days known before it, paced and cached
like the rest; only what Tempo still holds can be replayed. Flat out, that keeps the backends busy for as long as
the replay runs, and two replays at once can be more than a small stack has room for. So `backtest`, `eval -live` and
`metricml replay` pace themselves, and `backtest` and `eval -live` can keep what they read:

- **`-pace`** (default `0.5`) is the most of each backend's time the replay's queries take: after each request the
  replay waits so their share stays under it, as long again as the request took at `0.5`, so a backend that slows
  down gets longer pauses. When a request times out, fails on the server or is refused for load (429), the replay
  waits 5 seconds before the next, doubling with each failure in a row up to 2 minutes. At `0.5` a replay takes
  about twice as long as flat out; `-pace 1` runs flat out, and `-pace 0.25` keeps the replay to a quarter of
  their time.
- **`-cache DIR`** keeps each answer on disk, so a backtest of the same period again, after a change to a prompt, the
  judging or the output, asks the stack nothing it asked before. Only ranges that ended at least an hour before the
  run are kept, as newer data may still be arriving; failed requests never are. A changed signal is a changed query,
  read anew. The directory can be shared by replays of several periods and stacks, and holds about as much as the
  log lines read, compressed; delete it when you're done.

The pacing is per replay: run one at a time on a small stack. The summary at the end says how many requests each
backend got, how long they took, how long the replay paused, and how many the cache answered.

## Changing the signals

- **Skip one:** if one signal makes most of the candidates, skip it ([`detect.disable`](configuration.md#detect)) or
  replace it with your own version of it ([`custom_signals`](configuration.md#custom_signals)).
- **Add your own:** a custom signal is a PromQL or LogQL query and the detectors that watch it.
- **The thresholds:** [`detect`](configuration.md#detect) sets how far a value must stray and how long, for every
  signal.

Run the backtest again after each change.

## Shadow mode and labelling

Run it live in shadow mode ([Notifications](notifications.md#shadow-mode)) and label what it finds in the web UI:
`useful`, `noise` or `wrong-cause`. The overview shows how many findings a day would notify, and how many of those
were useful: the numbers to decide when to turn notifications on.

## Holding back noise

Two findings of a problem marked noise, and none useful, and the Rules page and `detective rules` suggest the
narrowest [suppression rule](notifications.md#suppression-rules) that holds its candidates back. Add it to the
configuration, with an end date and a reason.

## Comparing models and prompts

`detective eval` takes the findings people gave feedback on and asks each variant to judge them again. Useful findings
should notify; noise ones shouldn't. For each variant it reports how many useful, noise and wrong-cause findings would
notify, the useful share (of the answers that would notify, how many are on useful findings), the tokens, cost and
time it took; then every case's answers side by side.

A wrong-cause label judged the explanation given then, and a variant may now give the right one: a notification with
it isn't a wrong one. So the useful share, which counts every wrong-cause notification against the variant, is the
lower bound, and the report ends with each answer that would notify on a wrong-cause case, its title and first cause
beside the explanation labelled wrong and the note people wrote with the label, to read. The cost is at
[`llm.prices`](configuration.md#llm) or as the provider reported it, so on OpenRouter variants compare by what they
actually cost.

- **Variants** come from a file given with `-variants`, such as
  [`deploy/eval-variants.example.yaml`](../../deploy/eval-variants.example.yaml): the config's model, another model on
  the same endpoint (`model`), another provider (a whole `llm` section, as in the config) or another prompt
  (`prompt`, a file). Without `-variants`, the config's `llm` is the one variant.
- **By default** each variant judges the stored evidence of each case, the tool answers included, in one request with
  no tools: every variant sees the same evidence, and none sees an earlier verdict. It needs only the store and the
  models.
- **`-live`** triages each case again as it looked when the live loop triaged it: today's evidence, and tools that see
  nothing later. It reads the stack as `backtest -triage` does, paced and with `-cache` as a backtest is
  ([its load](#the-load-a-replay-puts-on-the-stack)), and also measures how well a model uses the tools.
- **Detective's own load:** live triage sees Detective's own recent requests and restarts, so its load isn't taken for
  a problem. `-live` and `backtest -triage` rebuild that evidence from the metrics Detective exports about itself, so
  it's there as it was live; that needs Detective's `/metrics` scraped into the metrics store, and without it a WARN
  says the replays go without.
- **`-runs N`** judges each case N times. Models answer the same question differently from one time to the next; the
  unsteady column counts the cases whose answers disagreed on notifying.
- **`-parallel N`** makes N judgements at once, over all the variants, instead of one after another. Most of a
  judgement's time is the model's, so ten at once take little more than a tenth of the time. Each variant's
  [`requests_per_minute`](configuration.md#llm) still holds for its judgements together: raise it as far as the
  provider allows, or they wait for each other. With `-live` the stack is read faster too, within what `-pace` and the
  query layer allow. The report is the same; only the progress lines come in another order.
- `-cases` names findings to judge, labelled or not; `-since` keeps the recent ones; `-out` writes every answer as
  JSON lines.
- **A finding judged again** is a case for each judgement that got feedback: its earlier ones are named with `#n`,
  such as `5705f316#1`, with the candidate as that judgement saw it. `-live` replays a judgement made again at the
  time it was made, with the evidence item that says what joined since the judgement before, as the live loop gave
  it; feedback on that earlier judgement is in it only if it was given by then.

The evidence goes to every variant's endpoint, redacted again with the config's current masks, which may cover more
than when it was stored. Labelling findings in the web UI over time is what gives the comparison its weight.
