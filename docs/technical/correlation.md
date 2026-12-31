# Correlation

One problem raises several signals: a disk filling slows a database, its queries time out, the service in front of
it logs errors. Correlation groups the signals of one problem into a candidate, the unit triage judges, so the LLM
sees the whole of it once instead of each clue alone.

## Candidates

Candidates group signals on the same workload, scope (a host or cluster) or group, and say when the same thing
happened at this time on earlier days. The [`entities`](configuration.md#entities) section says which labels name a
workload, a scope and a group; `detective discover` suggests it.

- **Signals related only by their host,** such as two containers' problems on one machine, join only when they start
  within 10 minutes of each other, so unrelated problems on a busy host don't share a candidate.
- **An alert** from the [webhook](alerts.md) and a signal on exactly the same entity join for as long as the
  candidate is open, however far apart they started: the alert is people's view of what Detective is tracking there.
- **Evidence that only joins,** such as the learned models' signals, draws nothing else in.
- **A signal without a host,** such as a trace service's latency, is about a workload that may run on several hosts. It
  brings no host into its candidate, and joins a candidate of the same workload on one host only when the two start
  within half an hour of each other.
- **Changes,** such as a restart or a deploy, are attached to a candidate from two hours before it started until it
  closes ([Detection](detection.md#changes)).
- **One signal can link two open candidates,** which are then one problem: they're folded into the oldest, unless
  another has a finding that notified, or would have in shadow mode. Then they're folded into that one, so its alert
  carries on instead of resolving while the other is judged again and notifies the same problem under another name;
  two that both notified stay apart, each with its alert.

## Judged again, and sealed

When signals it didn't have join a candidate after its verdict, it's judged again
([Triage](triage.md#judged-again)). After its fourth judgement, the first and three more, the candidate is sealed:
a signal that would join it opens a candidate of its own, which is judged, and only the candidate's own signals still
come back to it, such as after a restart.

## Restarts

Open candidates are saved, and carry on after a restart with their findings and annotations; see
[Operations](operations.md#restarts). A signal that comes back after a restart rejoins its own candidate and merges
nothing into it, as a sealed candidate takes back its own signal: started anew, as after a crash, it would otherwise
draw in whatever began on its host just then.
