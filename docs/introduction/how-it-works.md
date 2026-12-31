# How it works

Detective works in a loop, once a minute. Each step narrows down what's worth a person's attention.

```mermaid
flowchart LR
    data[Your monitoring data:<br/>metrics, logs, traces] --> clues[1. Find clues]
    clues --> cases[2. Group them<br/>into cases]
    cases --> judge[3. An AI model<br/>judges each case]
    judge --> check[4. Code checks<br/>the judgement]
    check --> tell[5. Tell people,<br/>or don't]
    tell --> feedback[People's feedback]
    feedback --> judge
```

## 1. Find clues

Every minute, Detective reads your metrics and, if you choose, your logs and traces. It compares each value with
what's usual for it at this time of day over the last two weeks, so a busy Monday morning isn't news but a quiet Monday
morning might be. In traces it looks for services failing in ways they haven't lately.

It comes with a list of what to watch for common software (servers, containers, Kubernetes, web services), and you
can add your own. It looks for:

- values far outside their usual range, or that jumped to a new level and stayed there;
- disks, memory and storage that will fill up within hours;
- servers so short of memory that programs keep waiting for it;
- things that stopped reporting, and services that keep crashing;
- log messages never seen before, error messages far more often than usual, and well-known failure messages such as
  "out of memory";
- services failing in ways they haven't in the last week, in their traces.

Each of these is a **signal**: a clue, not yet a conclusion.

## 2. Group them into cases

One fault usually leaves several clues: a full disk slows a database, the application in front of it times out, its
error logs fill up. Detective groups signals about the same thing (the same service, machine or group) at the same
time into one **candidate**, a case to look into. It adds what changed just before, such as a restart or a new
version, and whether the same thing happened at this time on earlier days.

## 3. An AI model judges each case

A few minutes after a candidate appears, once it has settled, Detective gives it to an AI model, the way you'd hand a
case to an engineer on call. The model gets:

- the signals, with the numbers behind them;
- examples of the log messages involved;
- what changed just before, what else is going wrong nearby, and which machines restarted together;
- what people said about the same problem before.

It can look up more on its own, a few times: other metrics, logs, traces and the alerts already firing. Then it gives
a **verdict**: is this a real problem (an anomaly), expected, or unclear; how serious; and why, citing the evidence.

Before anything reaches the model, Detective masks the passwords, keys and other secrets it recognises, and, if you
choose, IP addresses, emails, links and the values of labels you name
([What it needs](what-it-needs.md#what-the-ai-model-sees)).

## 4. Code checks the judgement

AI models can be confidently wrong, so Detective doesn't take the verdict on trust. Plain code checks it:

- every reason the model gives must point at real evidence, quote it exactly and get its numbers right, or it's
  removed;
- only hard evidence, such as a disk about to fill, can make a problem critical; the model's opinion alone can't;
- a failure in itself, such as a program the system killed for lack of memory, is at least a warning when the model
  calls it a problem, even if the program came back;
- a verdict the model isn't confident about is kept, but not sent to anyone.

The checks confirm the facts the model cites, not its reasoning: a cause built on real evidence can still be the wrong
cause, which is what people's "wrong cause" feedback is for. What's left is a **finding**.

## 5. Tell people, or don't

Every finding is saved, and marked in Grafana. A real problem at a severity you choose also goes to Alertmanager, up
to a daily limit you set, and your existing alert routing decides who hears of it: a chat room, email or a pager.

Detective starts in **shadow mode**: it finds, judges and marks findings in Grafana, but sends no alerts, until you
turn it off. That way you see what it would send before it sends anything.

Your own alert rules can be clues too. Alertmanager can send Detective the alerts it routes to it; Detective judges
each with everything else it sees, and sends its judgement back beside the alert, so whoever got the alert also gets
what's behind it.

## Feedback closes the loop

People mark each finding "useful", "noise" or "wrong cause" in Detective's web pages. Marking one noise ends its
alert at once. The next time the same thing happens, the AI model sees what people said. When something keeps being marked noise, Detective suggests a rule to
hold it back: judged but never sent, or not judged at all, which also saves the cost of asking the model.

The overview page shows how it's going: how many cases Detective found, how many findings it would send a day, how
many of those people marked useful, and what the AI model has cost.

![The overview page: candidates, findings and anomalies over a period, how many would be sent a day, how many of those were useful, and the steps from signals to notifications](../images/overview.png)

## And optionally: learned models

An experimental addition learns the usual shape of every metric you send it, after
[the approach](https://github.com/netdata/netdata/blob/master/src/ml/README.md) of the
[Netdata](https://github.com/netdata/netdata) monitoring tool, and adds its own clues to the cases, with live displays
of the models at work. See [Learned models](../technical/learned-models.md).

## Learn more

- [A finding, explained](a-finding-explained.md): one case from the first clue to the alert.
- The [technical documentation](../README.md#the-technical-documentation): [detection](../technical/detection.md),
  [correlation](../technical/correlation.md), [triage](../technical/triage.md),
  [verification](../technical/verification.md) and [notifications](../technical/notifications.md) in full.
