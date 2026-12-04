# Questions people ask

## Does it replace my alert rules?

No. Keep your alert rules for what you know matters: they're precise and immediate. Detective is for what you didn't
think to write a rule for. The AI model can see the alerts already firing, so a finding can say when one of your rules
is already on the problem.

## Does it work?

It's early. On the system it was developed on, it has caught real problems with their causes, and fewer of the findings
it sent were judged useful than the bar the project set itself for 1.0. Every system is different: its overview page
shows how many findings would be sent a day, and how many of those your team marked useful, so you judge it on yours
before it alerts anyone.

## Which AI model should I use?

Any service with the interface OpenAI made common works, hosted or your own. Detective comes with a tool,
`detective probe`, that tests what a given service supports, and another, `detective eval`, that compares models on
findings your team has already judged. A small, inexpensive model is a fine place to start; compare it against others
once you have some feedback to measure them by. See
[comparing models and prompts](../technical/tuning.md#comparing-models-and-prompts).

## Can it run without an AI model?

Yes. It still finds and groups clues, and its web pages list them, but it doesn't judge them, so it sends no alerts.
That's a useful way to see what it notices before choosing a model.

## Does my data leave my network?

Only what it sends to the AI model, and only if that model runs elsewhere. The secrets it recognises are always masked
first; IP addresses, emails, links and the values of labels you name are masked when you turn that on, which you
should for an outside service. If nothing may leave, run a model yourself. See
[what the AI model sees](what-it-needs.md#what-the-ai-model-sees).

## How noisy is it at first?

Expect more findings than you want in the first weeks: every system has its own harmless quirks. That's why it starts
in shadow mode. Before running it at all, a backtest shows what it would have found over the last week, so you can
switch off clues that don't suit your system. Then, in shadow mode, mark what it finds as useful or noise; that
teaches the AI model, suggests rules for the noise, and gives you the numbers to decide when it's ready to send
alerts. See [Tuning](../technical/tuning.md).

## What does it cost?

The software is free and open source. The AI model costs money if you pay for one: from a few euros a month to some
tens, depending on the model's prices, how long it thinks before answering and how much your system gives it to
judge. Detective counts what it spends. The bigger cost is your team's time, mostly in the first weeks. See
[what it costs](what-it-needs.md#what-it-costs) and [what your team would do](what-it-needs.md#what-your-team-would-do).

## Does it slow our monitoring down?

It's built not to. Its queries are few at a time and split into small pieces, so it doesn't overload your metrics or log
storage; it reads two weeks of history once at the start, and only what's new after that. It also tells the AI model
about its own queries, so its own load isn't mistaken for a problem.

## Can the AI model break something?

No. Detective only reads from your systems, and the model can only ask it to read more. Nothing the model writes is
run, and its claims are checked against the evidence before anyone sees them.

## What does "experimental" mean?

The learned models of every metric, their live displays, and the tools around them are new, and their settings and
behaviour may change in any release. The rest of Detective is in daily use. Before 1.0, any minor release may change
settings; each release's notes say what to do. See
[Learned models](../technical/learned-models.md#what-experimental-means).

## What if Detective, or the AI service, is down?

Your existing alerts carry on as before: Detective doesn't stand between them and anyone. If Detective stops
evaluating, the alert rules it ships with tell you; to hear when it's down altogether, alert on its scrape target, as
for any service. If the AI service is down, cases wait to be judged; a problem that's critical on
hard evidence alone, such as a disk about to fill, is sent anyway after half an hour, marked as not judged.

## Can we use it at work?

Yes, free. It's licensed under the GNU GPL, version 3 or later, whose conditions apply when you distribute Detective
itself, changed or not; running it inside your organisation puts no conditions on your own software.

## Who maintains it, and where is support?

It's maintained in spare time, with no paid support. Questions go to the project's
[Discussions](https://github.com/Scrin/detective/discussions), and bugs to its issues.

## Does it work with Kubernetes?

Yes: it understands the labels Kubernetes, Docker Compose and plain Prometheus use to name services and machines, and
watches what the common exporters report about them. It runs as a container. There are no ready-made Kubernetes
manifests yet.

## Where do I ask a question?

In the project's [Discussions](https://github.com/Scrin/detective/discussions). Bugs and feature requests go to
issues, and security problems are reported privately, as [`SECURITY.md`](../../SECURITY.md) says.
