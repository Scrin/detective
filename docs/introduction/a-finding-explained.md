# A finding, explained

This follows one made-up case through Detective, from the first clue to the alert and the feedback. The setting is a
small web shop: an API, a checkout service, a database, a cache and a worker that runs nightly jobs. The database and
the worker share a machine, `db-1`.

## 02:00: a new version goes out

At 02:00, the worker is updated to a new version. Among other things, the new version writes the nightly export into
a different folder, which happens to be on the same disk as the database's data. Nobody notices.

## 02:10: the clues

At 02:10 the nightly export starts. Over the next few minutes, Detective's minute-by-minute checks notice two things on
`db-1`:

- **The disk is filling.** The disk that holds the database's data has been about 60% full for weeks. Now it's rising
  steadily, and at this pace it will be full by about 04:20, in a little over two hours.
- **The disk is busy.** It's doing far more work than it usually does at this time of night.

Each becomes a **signal**. A disk that will fill within four hours counts as critical on its own: that's a fact about
the numbers, not anyone's opinion.

## 02:12: one case

Both signals are about the same machine at the same time, so Detective puts them into one **candidate**. It adds what
changed shortly before: the worker's new version at 02:00. It also checks the history: nothing like this happened at
this time on the last fourteen nights.

## 02:15: the AI model looks into it

Three minutes after the case appeared, with no new signals joining, Detective hands it to the AI model. The model reads
the two signals with their numbers, the change, and the history. It wants to know what's writing to the disk, so it
asks for the write rate of each program on `db-1`: the worker writes 41.3 MB a second, the database almost nothing. It
then reads the worker's recent log messages, which repeat one line: "writing export chunk to /var/lib/shop/exports".

Its **verdict**:

> **Anomaly, critical, high confidence.** The disk holding the database's data on db-1 will be full at about 04:20.
> **Probable cause:** the worker's new version, deployed at 02:00, writes its export at 41.3 MB/s into
> /var/lib/shop/exports, on the database's disk.
> **Next checks:** stop the export, or point it at another disk; compare the export path in the new version's
> configuration with the old one.

## 02:15: the checks

Before anything is sent, code checks the verdict against the evidence:

- the 41.3 MB/s is in the answer to the model's query, so it stays;
- the quoted log line is in the logs the model read, so it stays;
- the deploy at 02:00 is in the evidence as a change, so it stays;
- "critical" is allowed, because the disk forecast is hard evidence.

Had the model written "45 MB/s", or quoted a log line that isn't there, that cause would have been removed. Had it
called the problem critical with nothing but its own opinion, it would have been lowered to a warning. The checks
confirm that the facts are real, not that the reasoning is right: had the deploy been a coincidence, the engineer's
"wrong cause" feedback would say so.

## 02:16: the alert

The finding goes to Alertmanager, which posts it to the team's chat room:

> **db-1: the database's disk fills by about 04:20**
>
> The disk holding the database's data on db-1 will be full at about 04:20. Probable cause: the worker's new version,
> deployed at 02:00, writes its export at 41.3 MB/s into /var/lib/shop/exports, on the database's disk.
>
> _A link to the finding_

The link opens the finding in Detective's web pages, with every piece of evidence, the model's queries and answers,
and what the checks did. An annotation in Grafana marks when it started. The alert stays open while the problem lasts,
and resolves itself when it's over, or sooner when a later look finds it no longer worth anyone's attention, or
someone marks it noise.

For comparison, a usual "disk over 90%" alert rule would have fired at about 03:50, with half an hour left and nothing
about why.

## 02:30: the feedback

The engineer on call stops the export, moves its folder, and marks the finding **useful** in Detective's web pages.
The disk stops filling, the signals close, and so does the alert.

If the same thing happens again, the model will see that people found it useful last time. If instead it had been
harmless and marked **noise** twice, Detective would have suggested a rule to stop alerting about it.

## Learn more

- [How it works](how-it-works.md), step by step.
- In the technical documentation: [detection](../technical/detection.md) for the signals,
  [triage](../technical/triage.md) for the model's evidence and tools, [verification](../technical/verification.md)
  for the checks, and [notifications](../technical/notifications.md) for the alert.
