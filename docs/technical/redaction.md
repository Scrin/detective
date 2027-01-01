# Redaction: what the LLM sees

The LLM is a third party, unless you run your own. Everything Detective sends it is redacted first; this page says
what's sent and what's masked on the way.

## What's sent

- **For triage:** the [evidence pack](triage.md#the-evidence-pack) (signals and their series, log examples, the
  failing span names, HTTP statuses, status messages and error events' types and messages behind trace signals and
  signals that count a service's failed spans, reduced to patterns, with example trace IDs, one example trace's
  services, span names, durations and error messages for trace signals, changes, alerts, earlier findings and people's feedback and notes on them), the answers
  to the read-only queries it makes, entity names and the system card ([`system_card`](configuration.md#top-level)).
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
  every job's ([below](#labels-values)).

A placeholder is the same for the same value for as long as Detective runs, so triage can still see that two lines
are about the same address, and it's keyed with a random key, so it can't be reversed by hashing guesses.
`detective_redactions_total` counts what's masked, by mask. `url` also hides the upstream addresses in proxy errors,
which triage often needs to tell what failed, so `[ip, email]` suits most setups.

## Labels' values

[`redact.mask_labels`](configuration.md#redact) names labels whose values may name a person or a place, such as a
home automation entity's `friendly_name`. Each value gets a placeholder named after its label, such as
`friendly_name_3fa1`.

**Beside the label's name,** a value is masked in these forms:

- a selector or list of labels: `name="v"`, `name=v`, and the other matchers;
- JSON and Python dicts: `"name": "v"`, `'name': 'v'`;
- JSON inside a JSON string: `\"name\":\"v\"`;
- after a colon: `name: v`.

An unquoted value runs on over spaces until punctuation, an `@` or the next `label=`, as in a Home Assistant state's
`friendly_name=Living Room Lamp, …`.

**Anywhere,** as words of its own, once Detective knows the value. It learns them from the learned models' series as
they come, and every hour from the label's values in the metrics store and Loki over the last day, in the jobs given
(`detective_redact_known_values` counts them; up to 10,000 a label). A value that's a single word of letters, such as
`Sun` or `Kitchen`, or shorter than three characters, is masked beside its label's name only, as elsewhere it could be
an ordinary word, such as the day in a timestamp; a name with a space, a digit or punctuation, such as
`Living Room Lamp` or `light.hall`, is masked anywhere.

**Jobs:** with `jobs`, a label is masked only in those jobs' series. A value's job is the `job` label beside it, in the
same braces or else on the same line, as in a signal's summary that ends with its entity; where the text gives none,
as in a breakdown by the label or a log line's fields, the value is masked. Without `jobs`, a common label such as
`name` is masked in every job's series, such as containers' names.

## Elsewhere

- **The store** keeps the evidence and the LLM's transcripts as they were sent, redacted, and the web UI shows them
  to whoever can reach it ([Web UI](web-ui.md#authentication)).
- **Traces:** with [`tracing.capture_llm_content`](observability.md#tracing), the LLM's messages are on spans,
  redacted as sent; it's off by default.
- **Logs:** raw log lines and the LLM's text appear only at TRACE ([Logging](observability.md#logging)).
