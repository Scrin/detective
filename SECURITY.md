# Security

## Reporting a vulnerability

Please report vulnerabilities privately, through GitHub's
[**Report a vulnerability**](https://github.com/Scrin/detective/security/advisories/new) button on this repository's
Security tab, not in a public issue. Say what's affected, how to reproduce it, and what it lets someone do; a
redacted configuration and log lines help.

Detective is maintained in spare time. Reports are acknowledged as soon as they've been read, usually within a week,
and fixed in a new release, with an advisory once the fix is out. You're credited in the advisory unless you'd rather
not be.

## Supported versions

Fixes go into the next release. Until 1.0, only the latest release is supported: upgrade to get a fix.

## What's in scope

Detective's code, its container image and the files in `deploy/`. Vulnerabilities in the stack it watches (Loki,
Mimir, Tempo, Grafana, Alertmanager, PostgreSQL) or in an LLM provider belong with those projects, unless Detective
makes them reachable or worse.

## Running it safely

What an operator decides, and the [documentation](docs/README.md) describes:

- **The API and the web UI** show findings, their redacted evidence and the LLM's transcripts, and take feedback,
  changes to log levels and, with the learned models, metrics pushed with `remote_write`. Without `server.auth`,
  Detective trusts everyone who can reach its port. It answers only requests addressed to its own names, so a web page
  can't reach it through the browser of someone on that network (DNS rebinding); `server.allowed_hosts` adds names.
  Whenever Detective is reachable beyond a trusted network, put it behind `server.auth` and TLS, or an
  authenticating reverse proxy. Give the Prometheus servers that push `server.push_auth`, a credential that can only
  push, rather than `server.auth`'s, and Alertmanager `server.alerts_auth`, one that can only send alerts.
- **Credentials** for the stack, the store and the LLM are read from files (`*_file` settings) and never logged.
  Detective only queries Loki, Mimir and Tempo, so read-only credentials do for them; Grafana's token needs to write
  annotations only if annotations are on, and Alertmanager receives the alerts it sends.
- **What reaches the LLM** is redacted first: secrets always; IPs, emails, URLs, your own patterns and the values of
  labels you name, when configured. The provider still sees the redacted evidence: choose one whose data handling you
  accept. `tracing.capture_llm_content` is off by default, so traces carry no LLM messages.
- **The LLM's answers** come from text that includes log lines, so they're treated as untrusted: the web UI shows
  them as text only, never as HTML or links, and the verifier checks the causes a verdict cites against the
  evidence, dropping what it can't find there, before anything notifies.
