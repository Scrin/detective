# What Detective is

Detective keeps an eye on your systems and tells you when something is wrong that nobody wrote an alert for. It reads
the monitoring data you already collect, notices what's unusual, asks an AI model whether it matters, checks the
answer, and only then tells someone.

## The problem it solves

Most monitoring works through alert rules: someone decides in advance that "disk over 90%" or "more than 5% errors"
is worth waking up for. That catches the problems someone thought of. It misses the rest: a service that's slower than
it usually is at this hour, a log message nobody has seen before, a queue that grows a little more each day.

Looking for everything unusual has the opposite problem. A system of any size does something unusual every few
minutes, and almost all of it is harmless: a backup running, a deploy, a busy Monday. Tell people about all of it,
and they stop listening.

Detective sits between the two. It looks for everything unusual, and then works out which of it matters before
bothering anyone.

## How it decides

- **It looks for clues** with plain statistics: a value far outside its usual range for this time of day, a disk
  that will fill within hours, an error message that has never appeared before. That part is cheap, fast and
  predictable.
- **It groups clues** that belong to the same problem, so ten symptoms of one fault become one case.
- **An AI model judges each case,** much as an engineer on call would: it reads the evidence, can look up more
  (other metrics, logs, traces), and says whether it's a real problem, how serious, and why.
- **Code checks the judgement** against the evidence. The model has to quote real data and get its numbers right, or
  its claims are dropped; and only hard evidence, such as a disk about to fill, can make something critical. The
  checks confirm the facts the model cites, not its reasoning, so people's feedback still matters.
- **People's feedback** on each finding ("useful", "noise", "wrong cause") is remembered, so the same harmless thing is
  recognised next time, and rules to ignore it can be suggested.

[How it works](how-it-works.md) follows these steps in more detail, and [a finding, explained](a-finding-explained.md)
follows one case from the first clue to the alert.

## What it works with

Detective is built for the "LGTM" stack of open-source monitoring tools from Grafana Labs, which many teams already
run: [**L**oki](https://grafana.com/oss/loki/) for logs, [**G**rafana](https://grafana.com/oss/grafana/) for
dashboards, [**T**empo](https://grafana.com/oss/tempo/) for traces and [**M**imir](https://grafana.com/oss/mimir/)
(or [Prometheus](https://prometheus.io/)) for metrics. It needs at least the metrics; logs, traces and the rest each
add something. It sends its findings through
[Alertmanager](https://prometheus.io/docs/alerting/latest/alertmanager/), the same way your other alerts reach
people, and marks them in Grafana.

It runs on your own machines, as one small program with a database of its own. The AI model can be any service that
offers the interface OpenAI made common, which most AI providers and self-hosted model software also offer, so it can
be one you run yourself. [What it needs](what-it-needs.md) says more, including what the model gets to see.

## What it isn't

- **Not a replacement for your alert rules.** Keep the rules for what you know matters; Detective is for what you
  didn't think of.
- **Not an agent that fixes things.** It reads your monitoring data; the only things it writes are its own database,
  alerts and marks in Grafana. It never restarts, changes or deletes anything in your systems, and neither can the AI
  model it asks.
- **Not a black box.** Every finding shows the evidence, what the model said, what the checks removed, and why it was
  or wasn't sent.
- **Not finished.** It's an early release, in daily use on a real system, and still changing; the
  [FAQ](faq.md#does-it-work) says how well it does so far.

## Learn more

- [How it works](how-it-works.md), [a finding, explained](a-finding-explained.md), [what it needs](what-it-needs.md),
  the [glossary](glossary.md) and the [FAQ](faq.md).
- To try it: the [quickstart](../quickstart.md).
- The [technical documentation](../README.md#the-technical-documentation) has the full detail.
