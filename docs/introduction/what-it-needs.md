# What it needs

What Detective connects to, what it takes to run, what it costs, and what the AI model gets to see.

## What it connects to

- **Metrics, required:** Prometheus or Mimir, with about two weeks of history. Detective compares today with the last
  two weeks, so it detects from the first day; expect a few weeks of tuning in shadow mode before it alerts anyone.
- **A database, required:** PostgreSQL, version 15 or newer, for Detective's own records: findings, feedback and what
  it has learned. A small database is enough.
- **Logs, optional:** Loki, for clues from log messages. You choose which logs it reads.
- **Traces, optional:** Tempo, so the AI model can look at the requests behind a problem.
- **Dashboards, optional:** Grafana, for marking findings as annotations and for links into it.
- **Alerts, optional:** Alertmanager, to send findings to people, and to send Detective the alerts your own rules
  raise, for it to explain. Without it, findings are still saved and shown.
- **An AI model, optional:** any service with the interface OpenAI made common, which most AI providers and
  self-hosted model software offer. Without one, Detective still finds and groups clues, but doesn't judge them, so
  there are no findings to send.

## What it takes to run

One small program, as a container or a single file, on any Linux machine (Intel or ARM). It writes nothing to disk; its
records are in the database. Without the experimental learned models it needs about 100 MB of memory; the learned
models add about 8 KB for every metric they watch, under 1 GB for 100,000
([memory](../technical/operations.md#memory)).

## What it costs

Detective itself is free and open source. What costs money is the AI model, if you use a paid service: you pay for
the text sent to the model and the text it writes back, counted in "tokens", roughly four characters each.

- **Each case** is one request, plus one for each round of lookups the model makes (at most five by default). A case
  that grows is judged again, up to three more times, and one whose alert keeps firing is checked again once a day.
- **Each judgement** sends about 15,000 tokens when what Detective gathered settles it, and 30,000 to 50,000 when
  the model looks further, most of them the same conversation sent again for each round, which some providers charge
  less for. What comes back depends on the model: about 1,000 tokens from a model that answers
  straight away, and 15,000 to 20,000 from one that "thinks" at length before answering.
- **New log messages** are each classified once, many at a time; there are many in the first days and few after.
- **On the systems it's developed on,** 25 to 50 judgements a day: on a small system (about 30 kinds of clue watched,
  and logs from four groups of services), with a model that doesn't think, about three-quarters of a million tokens
  sent and twenty thousand written back a day; on a larger one with the learned models, with a model that thinks at
  length, about 1.6 million sent and 900,000 written back. Those were with at most three rounds of lookups; five, the
  default now, can add up to half as much again.

For scale: at an example price of €0.10 per million tokens sent and €0.40 per million written back, the first is about
€3 a month and the second about €15. Prices vary a lot between providers and models, so check yours. Detective counts
every request and token it uses, and, given your provider's prices, or with a provider that reports each request's
cost, what they cost: a day, a month, and each finding. Rules that skip judging known noise save tokens. If the
provider caps what you spend, Detective tells you when the cap is reached, rather than retrying.

## What your team would do

The bigger cost is people's time, mostly at the start:

1. **Set it up:** an engineer installs it, connects it to your monitoring and an AI model, and runs `detective check`
   until everything connects. The [quickstart](../quickstart.md) walks through it.
2. **Look back:** a backtest shows what it would have found over the last week, so clues that don't suit your systems
   can be switched off before it runs.
3. **Shadow mode:** it runs for real but sends no alerts. Someone reads its findings and marks each one useful or noise,
   a few minutes a day. On the system it was developed on, this ran for two weeks.
4. **Turn alerts on,** when its own numbers show that what it would send is worth sending.
5. **After that:** keep marking findings as they come, add the noise rules it suggests, and upgrade it from time to
   time.

## What the AI model sees

Unless you run the model yourself, it's a service outside your systems, so it matters what Detective sends it.

**What's sent:** the clues and the numbers behind them, examples of the log messages involved, what changed, other
alerts, what people said about the problem before, and the answers to the model's own lookups.

**What's masked first:**

- **Always:** passwords, keys, tokens and other secrets that Detective recognises.
- **When you turn it on:** IP addresses, email addresses and links, patterns of your own, such as customer numbers,
  and the values of labels you name, such as the names people give their devices. Nothing finds people's names in free
  text by itself.

Masked values become placeholders like `ip_3fa1`, the same one for the same value while Detective runs, so the model
can still tell that two lines are about the same address without seeing it. **Without these settings, personal data in
your logs and metrics reaches the model as it is.** [Redaction](../technical/redaction.md) has the detail.

Masking is off by default because it also hides details the model often needs, such as which server a failed request
was for, and because a model you run yourself doesn't need it. **If the model is an outside service, turn masking on.**
Whether a provider keeps, or trains on, what it receives depends on its terms: check them as you would for any service
that receives company data.

**Who can see the findings:** Detective's web pages show each finding with its evidence, log excerpts included, to
anyone who can reach them. Put them behind your company's login, or a password, so only your team can; the
[quickstart](../quickstart.md) shows how.

**What the model can do:** only read. Its lookups go to your metrics, logs, traces and alerts, read-only; it can't
change, restart or delete anything, and nothing it writes is run.

## Learn more

- [The FAQ](faq.md), and the [glossary](glossary.md).
- In the technical documentation: [compatibility](../technical/compatibility.md),
  [operations](../technical/operations.md), and [what triage costs](../technical/triage.md#what-it-costs).
- To try it: the [quickstart](../quickstart.md).
