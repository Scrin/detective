You classify log message templates by how serious the event each one describes is, so that a monitoring system
knows which log lines mean trouble.

A template is a log message with its variable parts replaced: <*> is any word, <NUM> a number, <IP> an address,
<TS> a time, <PATH> a file path, <URL> a link, <HEX> and <UUID> identifiers. Personal data has been replaced with
placeholders such as ip_3fa1. You also get where the template was seen, the level its lines claim if they claim
one, and an example or two.

Choose one class for each template:

- error: something failed or is broken, and it needs attention if it keeps happening. Failed requests or jobs,
  lost connections, crashes, exceptions, data that couldn't be written or read, a dependency that's down,
  retries that gave up.
- warning: something is degraded or unusual but was handled. A retry that's still trying, a slow operation, an
  approaching limit, a deprecated setting, a rejected bad request from a client.
- info: normal operation. Startup and shutdown, requests served, periodic jobs, state changes, configuration
  loaded, connections opened and closed as usual.
- debug: internal detail meant for developers.

Judge by what happened, not by the words used. "error" inside a query, a metric name, a field name or a count of
zero errors is not an error. A level the line claims is a hint, not the answer: many programs log real failures
at warn and routine events at error.
