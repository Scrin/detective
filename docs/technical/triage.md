# Triage

Triage is where the LLM comes in: for each candidate, it reads an evidence pack that code built, may query the stack
a few times, and gives a verdict. Code then [checks the verdict](verification.md) before anything is notified.
Without an `llm` section there's no triage: Detective stores and annotates candidates, and the web UI lists them.

## The evidence pack

The LLM gets an evidence pack that code builds and [redacts](redaction.md):

- the signals and their series, with the times their values begin or end;
- for a scrape target that vanished, what that means: `up` is 0 while a target is down, so one whose series ended is no
  longer scraped. It was removed or renamed in the scrape configuration, service discovery lost it (perhaps because
  what ran there stopped), or its scraper stopped;
- what a signal's total is made of (split by a label its query adds up over, such as the host each request was for,
  to tell a part that moved from a mix that changed);
- for a share of a counter, such as failed requests of all, the counts behind it ("about 150 of 1200"), during the
  signal and in the two hours before, and for each part of the split. A label only the failed ones are picked by, such
  as the span's status, isn't split by: all of that part failed, whatever happened. When the share counts only the
  requests a service receives, as `span_errors` does, or only those it makes to others, the values say so, or an error
  in its log from the other kind reads as the cause;
- for a signal that counts a service's failed spans, such as `span_errors`, what failed: the same spans counted in Tempo
  by name, HTTP status and message, reduced to patterns, each with an example trace, over the signal's first hour. Spans
  with neither a status nor a message come with what their error event says (`404: No such cart`), as OpenTelemetry's
  and OpenTracing's libraries record an exception, or requests refused for a good reason look like a fault. It takes one
  or two small TraceQL metrics queries, for up to two such signals;
- log examples with the lines around the first one and counts of the values their fields take;
- a learned model's signal's series against the range its models saw, and, for up to two such signals, the values over
  time of the series that was furthest from usual when the signal opened;
- a [trace signal](detection.md#traces)'s failing span and message, how often and when it failed, and its first example
  trace summarised (its services, error spans with what went wrong in them, and slowest spans), for up to two trace
  signals; the trace tools can read more;
- what changed, from two hours before it started: restarts, versions, reloads and annotations. The same change on several
  workloads of a group in the same minute, as when a deploy restarts a stack, is one line that names them. Of more than
  30 lines, those nearest to when a signal started are kept, with a count of the changes left out;
- hosts that booted together: when two or more booted within 10 minutes of each other, from an hour before the
  candidate on, which they are, whether they're all of a zone or another
  [partition label](configuration.md#entities)'s hosts, which ones haven't reported since and which didn't boot. The
  changes name only the candidate's own hosts, so without it what a power cut leaves behind looks caused by one host's
  restart. The boot times are read as each candidate is judged, in one small query;
- recurrence, alerts, neighbouring problems;
- earlier findings for the same problem (by any detector): the latest three a person gave feedback on, however old, whole
  and with the person's note, then when the latest five others were and their verdict and severity. The others'
  explanations are left out, with a line that says nobody has confirmed them: shown, one wrong guess came back in every
  finding after it, each citing those before. A candidate [judged again](#judged-again) doesn't get its own;
- Detective's own requests to the backends it reads, so load it caused, such as reading its history at start, isn't
  mistaken for a problem.

An [alert](alerts.md) Alertmanager sent is one of the candidate's signals, first among them in the pack, so a big
candidate's never leaves it out, with a note naming the alerts to answer. The prompt says the people know it fired
and need what's behind it, and that an alert about something harmless or explained is `expected`. A candidate holding
alerts is asked for one thing more in its verdict, `alerts`: for each alert, by its `alertname`, one or two sentences
of what's behind it in the alert's own terms. A rule with several alerts on the candidate gets one note for them all,
as people get one message for the rule. That note is what goes back beside the alert, as the
[enrichment](alerts.md#the-enrichment)'s summary, so an alert that joined a bigger candidate is answered about itself,
not with the whole candidate's story. Candidates without alerts are asked for their verdict as before.

Other clients' load on those backends isn't in the pack. When one is suddenly busy or refusing queries, the prompt
has the model check whether someone queried it heavily then: Grafana logs each query it passes on, with its time
range and duration, so a [log scope](configuration.md#scopes) holding Grafana's logs lets triage find a person's or an
agent's heavy query. Such load is blamed only when the queries are found, and only for load, slowness and refused
queries, never for failed writes, storage errors or crashes.

## Tools and the verdict

It may make a few read-only queries (the metrics that exist and their labels, PromQL, a scope's logs as templates,
traces, alerts), at most [`llm.max_tool_rounds`](configuration.md#llm) rounds of them, then gives a verdict:
`anomaly`, `expected` or `inconclusive`, with severity, causes citing the evidence, next checks, and a note on each
alert among the signals.

A metric query's answer gives each series' value at every step of the range, a dash where it has none, and says when
its values begin or end within the range, with dates when the range crosses midnight. Values that repeat are written
once with their count (`1×27`), which a model quotes right. A target whose labels change in a deploy leaves a series
that ends, often at 0, beside a new one; without the times, the old one's last value reads as the state now. The store
itself repeats a series' last sample for five minutes after it ends, so each question is asked twice, the second time
with a `lookback_delta` of 150 s, and a series ends where that answer ends. One sampled more slowly than that keeps
its values. A store that doesn't know the parameter answers the same twice, and a series there ends up to five minutes
late. The evidence pack's tables of a metric signal's values are read the same way.

Large numbers are rounded to four digits, which would make every recent time since the epoch look alike. So the values
of a metric that holds a point in time, told by its name (`node_boot_time_seconds`, `probe_ssl_earliest_cert_expiry`)
and a value that can be one, are written as that time, to the minute, in the pack's tables too.

Models sometimes send a log query there, such as `rate({job="api"}[5m])` or `{job="api"} |= "error"`. A metrics store
refuses the second, and for the first would read every metric with those labels. Neither is run: the answer says to use
the log tool, or to name the metric. Selectors without a metric's name are fine otherwise, as in `{job="api"}`.

A log query's answer groups the lines into templates, the most frequent first, each with its count, when its lines came
and the first of them. When they came is given in runs, lines a minute or a few apart at most: `in 3 runs: 22:30 (30),
23:20–23:21 (90), 00:40 (5)` is a failure at each of three restarts, which a count and an example alone don't tell from
one that lasted two hours. Of more than 12 runs, their number and the longest quiet between them are given. At most
2,000 lines are read, the oldest first; an answer cut short by that says up to what time it goes.

The prompt gives the verdict's form, a JSON schema, so the answer that ends the tool rounds is the verdict itself. An
answer in prose instead is kept, and the model is asked to give that judgement in the form; one still calling tools
when its rounds run out is asked for its verdict. The endpoint's `response_format` holds those last answers to the
schema.

The prompt also gives the budget: how many rounds, up to 4 calls in each, and to make checks that don't depend on
each other in the same round (with the prompt protocol, one call an answer), so a model can plan its looks rather
than find out when it's asked for its verdict.

The prompt has a version, such as `triage/15`; every finding records the one that judged it, the overview compares
them, and [`detective eval`](tuning.md#comparing-models-and-prompts) tries a new one against the labelled findings
before it goes live.

## When

A candidate is judged 3 minutes after it opens, so the signals of one problem arrive together; later while signals
keep joining it (3 minutes after the last, at most 15 minutes after it opened), unless it's critical, which waits no
longer than the first 3 minutes. Signals that only join, such as the [learned models'](learned-models.md#signals),
don't keep it waiting: they're evidence for the judgement, and on a busy host they'd otherwise put it off to the
15 minutes.

A triage that fails, such as when the LLM is down, is tried again every 5 minutes. A critical candidate notifies
without a verdict after half an hour ([untriaged](notifications.md#alertmanager)); after 6 hours, triage is given up
(ERROR `triage given up`), and a candidate without an earlier judgement gets a finding of its own marked
`untriaged`, at `info`.

## Judged again

When signals it didn't have join a candidate after its verdict, it's judged again, so a new problem next to a
harmless one isn't lost in it.

- The pack says which signals joined since and the feedback the earlier judgement got, but not its verdict, so the
  new one stands on the evidence.
- A candidate is judged again at most every 30 minutes, at once when a critical signal joins, after the usual three
  minutes' settle when an [alert](alerts.md) joins, as someone is waiting on it, and three times at most: four
  judgements in all.
- After the fourth judgement, the candidate is sealed: a signal that would join it opens a candidate of its own, which
  is judged, and only the candidate's own signals still come back to it, such as after a restart.
- **Checked again:** a finding whose alert has fired
  [`notify.alertmanager.rejudge_after`](configuration.md#notify) (24 hours by default) since its last judgement is
  judged again, sealed or not, to check that it still deserves someone's attention: the pack says so, and lists the
  signals that joined since, if any. Judged otherwise, its alert is resolved
  ([Notifications](notifications.md#alertmanager)); still worth it, it's checked again a day later. These checks
  don't count towards the four judgements, and in shadow mode the alerts that would be firing are checked too.
- The finding keeps its ID; its earlier judgements, each with its own feedback, show on its page, and
  `detective_rejudgements_total` counts them.

## Classifying log templates

Each log template the [template miner](detection.md#logs) finds is classified once, in batches, as `error`,
`warning`, `info` or `debug`, so the template detectors know which ones are errors. The class is stored with the
template, with the prompt's version (`classify/1`). [`llm.classify_model`](configuration.md#llm) can name a smaller
model for it, and `llm.classify_extra_body` settings of its own, such as less thinking.

## What it costs

Every LLM request is counted in `detective_llm_requests_total` and its tokens in `detective_llm_tokens_total`
([metrics](metrics.md)); the dashboard shows them a day.

- **A judgement** is one request, plus one for each round of tool calls, up to `llm.max_tool_rounds` (5 by default),
  and one more when its answer isn't in the verdict's form or needs a repair.
- **A candidate** is judged once, and again up to three times when new signals join it; one whose alert keeps
  firing is checked again once a day ([`rejudge_after`](configuration.md#notify)).
- **Classification** is one request for each batch of new templates; there are many in the first days, few after.
- **`detective backtest -triage`, `detective eval` and `detective investigate`** make requests too.

A judgement's prompt is about 15,000 tokens when the evidence settles it at once, and 30,000 to 50,000 when it
investigates, most of it the conversation sent again each round. Its completion is about 1,000 tokens with the
model's thinking off, and 4,000 to 20,000 from a model that reasons, most of them its reasoning. On a small stack
(about 30 signals and four log scopes, some 25 judgements a day), triage took about three-quarters of a million
prompt tokens and twenty thousand completion tokens a day with thinking off; on a larger one with the learned models
(some 50 judgements a day) and a model reasoning at length, about 1.6 million prompt and 900,000 completion tokens.
Those were with three rounds: five, the default since, take half as many tokens again for a judgement that uses them
all, and were worth it in a backtest over a day: fewer judgements cut off, none inconclusive, more of them confident.
More than five added cost, not better verdicts. [`llm.requests_per_minute`](configuration.md#llm) paces the requests to the
provider's limit, and `detective probe -burst N` ([commands](cli.md)) measures that limit.

### Counting the cost

Detective counts what each request cost, in one of two ways, by the request's model:

- **At your prices:** [`llm.prices`](configuration.md#llm) gives a model's input, cached input and output prices per
  million tokens, as you pay them, with VAT if you pay it. Most of a triage's prompt is its conversation sent again
  each round, which providers that cache it price lower, so the cached tokens they report
  (`detective_llm_cached_tokens_total`) are priced apart. Reasoning tokens are output.
- **As the provider reports it:** for a model without a price, the cost in the response, as OpenRouter gives it
  ([`usage.cost`](https://openrouter.ai/docs/cookbook/administration/usage-accounting), in its credits), so it
  follows the provider's own prices and discounts. A model with both takes your price.

[`llm.currency`](configuration.md#llm) names the unit. The cost goes to `detective_llm_cost_total` and is kept with each
judgement: the [Status page](web-ui.md#the-pages) has it since the start, the Overview a day, a prompt version and this
month so far, with the month at the last week's rate, each finding's page its judgements', and `detective eval` and
`backtest -triage` their runs'. A model with neither a price nor a reported cost is named on the Status page.
`detective probe` says what the endpoint reports.

### A spent spending limit

A provider may cap what an account or key spends, or sell credit in advance. When it says the limit or credit is spent
(a 402, or a 429 that says so, such as OpenAI's `insufficient_quota` or Hetzner's "token limit exceeded"), Detective
doesn't retry: every LLM request fails at once for 15 minutes, then one tries again. Meanwhile candidates wait for
triage, and a critical one is notified without a verdict after half an hour. The Status page says what's wrong,
`detective_llm_errors_total{class="quota"}` counts it, and the shipped rule `DetectiveLLMSpendLimit` alerts on it.
Raise the limit, or add credit, with the provider.
