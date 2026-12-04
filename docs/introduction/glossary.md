# Glossary

The words Detective's pages, alerts and documentation use, in plain terms.

**Alertmanager:** the part of a [Prometheus setup](https://prometheus.io/docs/alerting/latest/alertmanager/) that
delivers alerts to people: chat, email, pagers. Detective sends its findings there, so they arrive the way your other
alerts do.

**Anomaly:** the verdict that something is a real problem. The other verdicts are *expected* (unusual but harmless,
such as a planned restart) and *inconclusive* (the evidence isn't enough to tell).

**Backtest:** running Detective over the past, such as the last week, to see what it would have found, without telling
anyone. It's how to tune it before it runs for real ([Tuning](../technical/tuning.md)).

**Baseline:** what's usual for a value at this time of day, worked out from the last two weeks.

**Candidate:** a case to look into: the signals of one problem, grouped together with what changed just before. The AI
model judges candidates, not single signals.

**Change:** something that happened just before a problem and may explain it: a restart, a new version, a
configuration reload, or a note someone added in Grafana.

**Detector:** one way of spotting something unusual, such as a value far outside its usual range or a disk that will
fill soon. Each detector raises signals.

**Entity:** the thing a signal is about, named by the labels your monitoring already uses. Detective knows three
levels: a *workload* (a service or container), its *scope* (the machine or cluster it runs on) and a *group* (a
project or namespace).

**Evidence pack:** everything the AI model is given about a candidate: the signals and their numbers, log examples,
changes, other alerts and earlier feedback.

**Exporter:** a small program that publishes a piece of software's measurements for Prometheus to collect, such as
the one for a server's disks and memory ([the common ones](https://prometheus.io/docs/instrumenting/exporters/)).

**Feedback:** what people say about a finding: *useful*, *noise* or *wrong cause*. The AI model sees it the next time
the same problem comes up.

**Finding:** a candidate's judgement, after the checks: the verdict, how serious, the causes, and whether it was
sent.

**Label:** a name and value attached to a metric, log line or trace, such as `host=db-1` or `service=checkout`; how
monitoring says what a measurement is about.

**Learned models:** an experimental part that learns the usual shape of every metric you send it and raises its own
signals ([Learned models](../technical/learned-models.md)).

**LGTM:** a stack of open-source monitoring tools: Loki (logs), Grafana (dashboards), Tempo (traces) and Mimir or
Prometheus (metrics).

**Log:** the lines of text programs write about what they're doing, such as "request served" or "connection lost".

**Log scope:** a set of logs you've chosen for Detective to read, such as one application's. Not to be confused with
an entity's scope.

**Log template:** a log message with its changing parts, such as numbers and names, taken out, so that thousands of
lines that say the same thing count as one kind of message.

**Metric:** a number measured again and again over time, such as a disk's free space or a service's requests a second.
Each kind of measurement for each thing it's about is one *series*.

**Release, 0.x and 1.0:** versions of Detective. Before 1.0, a new minor version (0.2, 0.3 and so on) may change
settings; each one's release notes say what to change.

**Severity:** how serious a finding is: *critical*, *warning* or *info*. Only hard evidence makes something critical.

**Shadow mode:** Detective finds, judges and marks findings in Grafana, but sends no alerts to people. It's how
Detective starts, until you turn it off, so you can see what it would send first
([Shadow mode](../technical/notifications.md#shadow-mode)).

**Signal:** a clue: one detector noticing one unusual thing about one entity. Most signals turn out to be harmless.

**Suppression rule:** a rule that holds back a problem people have judged not worth their attention, until a date you
choose. Detective suggests them from feedback ([Suppression rules](../technical/notifications.md#suppression-rules)).

**Token:** the unit AI services count and charge text in: roughly four characters, or three-quarters of a word
([what it costs](what-it-needs.md#what-it-costs)).

**Trace:** the path of one request through a system's services, with how long each step took.

**Triage:** the AI model's judgement of a candidate: reading the evidence, looking up more, and giving a verdict.

**Verdict:** the AI model's answer: anomaly, expected or inconclusive, with a severity and the reasons.

**Verifier:** the code that checks a verdict against the evidence before anything is sent, removing what it can't
confirm ([Verification](../technical/verification.md)).
