# Detective

Detective watches an LGTM stack ([Loki](https://grafana.com/oss/loki/), [Grafana](https://grafana.com/oss/grafana/),
[Tempo](https://grafana.com/oss/tempo/), and [Prometheus](https://prometheus.io/) or
[Mimir](https://grafana.com/oss/mimir/)) and aims to report only the anomalies that matter, each backed by checked
evidence. Cheap statistical detectors find the clues, an LLM (the AI model) judges them, and code verifies the LLM's
claims before anything is notified through
[Alertmanager](https://prometheus.io/docs/alerting/latest/alertmanager/) or Grafana annotations.

It's self-hosted: one static binary in a slim multi-arch image, one YAML file, a PostgreSQL database for its store,
and any OpenAI-compatible LLM endpoint.

**New to this?** [What Detective is](docs/introduction/what-detective-is.md) explains it in plain words, without the
monitoring jargon.

## What it does

- **Detects:** a shipped catalogue of PromQL for common exporters, and the log scopes you choose, feed detectors of
  deviations from the usual range at this time of day, level shifts, disks and memory filling, absences, crash loops,
  new or surging error messages and known failure signatures. Baselines come from your metrics store's history, so it
  detects from the first day. [Detection](docs/technical/detection.md)
- **Correlates:** the signals of one problem become one candidate, with the restarts and deploys before it, and
  whether it happened at this time on earlier days. [Correlation](docs/technical/correlation.md)
- **Triages:** an LLM judges each candidate from an evidence pack that code builds and redacts, with a few read-only
  queries of its own, and gives a verdict, a severity and the causes. [Triage](docs/technical/triage.md)
- **Verifies:** code checks every cause against the evidence, quotes and numbers included, and only deterministic
  evidence makes a finding critical. [Verification](docs/technical/verification.md)
- **Notifies and learns from feedback:** findings go to Grafana as annotations and, once you turn its shadow mode off,
  to Alertmanager, where a finding's alert resolves once a later look finds it harmless. People mark findings useful
  or noise: noise ends the alert, later triage sees the label and your note, and the labels suggest rules to hold noise
  back.
  [Notifications and feedback](docs/technical/notifications.md)
- **Explains your alerts:** Alertmanager can send Detective the alerts your own rules raise; each is judged with
  everything else Detective sees, and the judgement goes back beside the alert: what's behind it and why.
  [Investigating alerts](docs/technical/alerts.md)
- **Learned models (experimental):** with Prometheus's `remote_write`, a ring of small models of every series you
  send, after [Netdata's machine learning](https://github.com/netdata/netdata/blob/master/src/ml/README.md), with
  live displays of them at work.
  [Learned models](docs/technical/learned-models.md)

## What you see

A finding is an alert like any other in your Alertmanager routes, with a title, the causes and links to the evidence,
and an annotation in Grafana, on the dashboards you show Detective's annotations on. The web UI lists findings and
candidates for review and feedback, shows how well Detective has been judging, and says what's wrong with Detective
itself, if anything.

![A finding in Detective's web UI: its verdict and severity, the probable cause with the evidence it cites, a cause the verifier dropped, a timeline of its signals, and buttons for feedback](docs/images/finding.png)

## Status

> **Early, 0.x, and running against a real stack daily.** Detection, triage with tools, verification, notifications,
> the web UI with feedback, suppression rules and comparing models (`detective eval`) work. The learned models are
> experimental. Until 1.0, a minor release may change the configuration or the API: read its release notes before
> upgrading.

## What it needs

- **A metrics store:** Prometheus or Mimir, with about two weeks of history.
- **PostgreSQL 15 or newer,** a database of Detective's own.
- **Optionally:** Loki for log signals, Tempo for trace tools, Grafana for annotations and links, Alertmanager to
  notify, and an OpenAI-compatible LLM endpoint to triage. Without an LLM, Detective detects and lists candidates
  without judging them.

[Compatibility](docs/technical/compatibility.md) has the details and what CI tests, and
[what it needs](docs/introduction/what-it-needs.md#what-it-costs) what the LLM costs, which Detective counts.

## Get started

**Try it on a demo stack** from a clone of the repository: a synthetic shop with a fault every half hour, and
Detective watching it.

```sh
docker compose -f deploy/dev/compose.yaml up --build
```

**Run it on your stack:** the [quickstart](docs/quickstart.md) goes from a first configuration and `detective check`,
through a backtest and shadow mode, to notifications, with Docker Compose; on Kubernetes,
[`deploy/kubernetes`](docs/technical/operations.md#kubernetes) has the manifests.

## Documentation

- [The documentation](docs/README.md): its map.
- **The introduction, for anyone:** [what Detective is](docs/introduction/what-detective-is.md),
  [how it works](docs/introduction/how-it-works.md), [a finding, explained](docs/introduction/a-finding-explained.md),
  [what it needs](docs/introduction/what-it-needs.md), the [glossary](docs/introduction/glossary.md) and the
  [FAQ](docs/introduction/faq.md).
- **How it works:** [architecture](docs/technical/architecture.md), [detection](docs/technical/detection.md),
  [correlation](docs/technical/correlation.md), [triage](docs/technical/triage.md),
  [verification](docs/technical/verification.md), [notifications](docs/technical/notifications.md),
  [redaction](docs/technical/redaction.md), [learned models](docs/technical/learned-models.md).
- **Running it:** [operations](docs/technical/operations.md), [observability](docs/technical/observability.md),
  [tuning](docs/technical/tuning.md), [the web UI and API](docs/technical/web-ui.md),
  [commands](docs/technical/cli.md).
- **References:** [configuration](docs/technical/configuration.md), [metrics](docs/technical/metrics.md),
  [API](docs/technical/api.md).

## Security and privacy

The LLM sees the evidence Detective sends it, redacted first: the secrets it recognises are always masked, and IP
addresses, emails, links and the values of labels you name are masked when you turn that on; without it, personal
data in your logs and labels reaches the LLM. [Redaction](docs/technical/redaction.md) says what's sent and what's
masked. Without `server.auth`, Detective trusts everyone who can reach its port: [`SECURITY.md`](SECURITY.md) says
how to run it safely and how to report a vulnerability.

## Questions and contributing

Questions go to [Discussions](https://github.com/Scrin/detective/discussions); bugs and feature requests to issues.
Patches are welcome: [`CONTRIBUTING.md`](CONTRIBUTING.md) says how.

## Acknowledgements

- **[Netdata](https://github.com/netdata/netdata):** Detective's learned models follow
  [Netdata's machine learning](https://github.com/netdata/netdata/blob/master/src/ml/README.md) almost step for step,
  written from its published description: each series gets a ring of small k-means models trained on its recent
  history, and a value that every model finds unusual is anomalous.
- **[Antti Komulainen](https://www.linkedin.com/in/antti-komulainen-72a18513b/)** and Vigil, his anomaly detector,
  not yet public: many of Detective's ideas come from Vigil, the learned models and their live displays among them,
  and the two have traded ideas since.

## Licence

Detective is free software: you can redistribute it and/or modify it under the terms of the GNU General Public
License as published by the Free Software Foundation, either version 3 of the License, or (at your option) any later
version (SPDX: `GPL-3.0-or-later`). It is distributed in the hope that it will be useful, but without any warranty;
without even the implied warranty of merchantability or fitness for a particular purpose. See [`LICENSE`](LICENSE)
for the full text.

It is built with Go, Go modules and, in its web UI, npm packages under their own permissive licences. Their licence and
notice files are collected into `third-party-notices.txt`: the web UI serves it at `/third-party-notices.txt`, linked
from its footer, and the image carries it in `/usr/share/doc/detective/` beside the licence.
