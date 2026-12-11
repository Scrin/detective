# Detective's documentation

Start with the [README](../README.md) for what Detective is, then the [quickstart](quickstart.md) to run it. The rest
is in two layers. Not an engineer? Start with the introduction below.

## The introduction

For anyone, technical or not: what Detective is, what it does and what it needs, in plain words.

- [What Detective is](introduction/what-detective-is.md): the problem it solves, and what it isn't
- [How it works](introduction/how-it-works.md): the five steps, from the first clue to telling people
- [A finding, explained](introduction/a-finding-explained.md): one made-up case, followed from start to end
- [What it needs](introduction/what-it-needs.md): what it connects to, what it costs, what the AI model sees
- [Glossary](introduction/glossary.md): the words Detective uses
- [Questions people ask](introduction/faq.md)

## The technical documentation

For the people who run Detective and change it: how each part works, and the references.

**How it works**

- [Architecture](technical/architecture.md): the loop, what's stored, the principles, where things are in the code
- [Detection](technical/detection.md): the detectors over metrics and logs, and the changes they watch
- [Correlation](technical/correlation.md): signals grouped into candidates
- [Triage](technical/triage.md): the evidence pack, the LLM's tools and verdict, judging again, and what it costs
- [Verification](technical/verification.md): what code checks before a finding goes anywhere
- [Notifications and feedback](technical/notifications.md): shadow mode, Alertmanager, Grafana, feedback and
  suppression rules
- [Redaction](technical/redaction.md): what the LLM sees, and what's masked
- [Learned models](technical/learned-models.md) (experimental): models of every pushed series, and the live displays
- [Investigating alerts](technical/alerts.md): the alerts Alertmanager sends, taken as signals and judged with the rest

**Running it**

- [Operations](technical/operations.md): the image, the store, restarts, memory, upgrading, backups
- [Observability](technical/observability.md): metrics, alert rules, the dashboard, logging and tracing
- [Tuning](technical/tuning.md): backtests, shadow mode, labelling, suppression and comparing models
- [The web UI and the API](technical/web-ui.md)
- [Compatibility](technical/compatibility.md): what it works with, and what CI tests
- [Commands](technical/cli.md)

**References**

- [Configuration](technical/configuration.md): every setting
- [Metrics](technical/metrics.md): every metric Detective exports
- [API](technical/api.md): every endpoint, its parameters and what it returns

**Changing it**

- [Development](technical/development.md): building, testing and the web UI
- [`CONTRIBUTING.md`](../CONTRIBUTING.md) and [`SECURITY.md`](../SECURITY.md)
