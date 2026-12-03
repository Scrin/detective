# Redaction: what the LLM sees

The LLM is a third party, unless you run your own. Everything Detective sends it is redacted first; this page says
what's sent and what's masked on the way.

## What's sent

- **For triage:** the [evidence pack](triage.md#the-evidence-pack) (signals and their series, log examples, changes,
  alerts, earlier findings and their feedback), the answers to the read-only queries it makes, entity names and the
  system card ([`system_card`](configuration.md#top-level)).
- **For classification:** new log templates, where they were seen, and an example line or two.
- **For `detective eval`:** stored evidence, to every variant's endpoint, redacted again with today's masks.

The LLM can only read: its tools query the metrics store, Loki, Tempo and Alertmanager, and nothing it answers is
run or changes anything.

## What's masked

Secrets are always masked. IPs, emails, URLs, patterns of your own (`mask_patterns`) and the values of labels you name
(`mask_labels`) are replaced with stable placeholders before anything reaches the LLM, when
[`redact`](configuration.md#redact) turns them on (`mask: [ip, email]`); a scope can add masks of its own, which
apply to all text the LLM sees too.

- **Secrets:** tokens, passwords, keys and credentials in URLs, always.
- **`ip`, `email`, `url`:** only when `redact.mask` names them. Without them, client addresses, emails and user IDs in
  metric labels, trace attributes and log lines reach the LLM as they are. `url` masks whole links, also JSON-escaped
  or percent-encoded inside another URL, such as the pages a chat server's users preview; request paths without a
  scheme stay.
- **Your own patterns:** `mask_patterns`, such as a customer ID.
- **Labels' values:** `mask_labels`, such as a home automation entity's `friendly_name`, in the jobs you name or
  every job's. A value is masked wherever its label's name is written beside it, as in a selector, JSON or a log line's
  fields. Once Detective has seen the value in its series, it's masked anywhere in the text too, unless it's a single
  plain word, which could be an ordinary one.

A placeholder is the same for the same value for as long as Detective runs, so triage can still see that two lines
are about the same address, and it's keyed with a random key, so it can't be reversed by hashing guesses.
`detective_redactions_total` counts what's masked, by mask.

## Elsewhere

- **The store** keeps the evidence and the LLM's transcripts as they were sent, redacted, and the web UI shows them
  to whoever can reach it ([Web UI](web-ui.md#authentication)).
- **Traces:** with [`tracing.capture_llm_content`](observability.md#tracing), the LLM's messages are on spans,
  redacted as sent; it's off by default.
- **Logs:** raw log lines and the LLM's text appear only at TRACE ([Logging](observability.md#logging)).
