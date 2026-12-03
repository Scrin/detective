# Operations

Running Detective day to day: the image, its store, restarts, memory, upgrades and backups. The
[quickstart](../quickstart.md) sets it up with Docker Compose; [Observability](observability.md) covers watching it.

## The image

The image runs `detective run` by default, as UID 65532 with no shell, on amd64 and arm64. It writes nothing to disk,
so it runs with a read-only root, no volume, no capabilities and no privilege escalation, as the quickstart's Compose
file has it; CI runs every image that way. Secret files must be readable by that UID; for files only you can read,
such as a `0600` key, run it as your own user (`--user "$(id -u):$(id -g)"`, or `user:` in Compose).

Images are tagged by release (`v0.2.0`), by release line (`0.2`), by commit (`sha-…`) and `edge` for the newest commit
on `master`. Run a release or a release line; `edge` is for trying what's next.

## The store

The store is a PostgreSQL database (15 or newer) of Detective's own: candidates, findings, feedback, log templates and
the history saved for restarts. Detective creates and updates its tables at start, and waits for the database when it
can't reach it. One `detective run` uses a database at a time: a second waits until the first stops. The
[configuration reference](configuration.md#store) has the settings.

## Restarts

Detective saves each signal's baseline history in its store (every 6 hours and when it stops), and what it learned of
its log templates' usual rates (every 10 minutes and when it stops). A restart reads only what's newer, instead of two
weeks of history from the metrics store and Loki and a day of log lines.

- History saved with other settings, such as a changed signal query, entity mapping or scope, is read again whole; so
  is all of it when the store is empty. On a stack with about 1,700 series of two weeks, the saved history is at most
  about 20 MB.
- The detectors' state is saved with the history, so a signal open at the stop stays open after the restart, under the
  looser condition for staying open rather than the one for opening, and candidates open at the stop carry on with
  their findings and annotations.
- A signal whose state wasn't saved, as after a crash, ends at the stop; when it opens again within 30 minutes, it
  joins its candidate instead of starting another.
- Either way a restart doesn't triage, annotate or notify the same problem twice. A candidate whose signals don't come
  back in that time ends at the stop, and one that had already gone quiet ends where it did, as without the restart.

The learned models are saved and restored too ([Learned models](learned-models.md#how-it-works)).

## Memory

Without the learned models Detective needs about 60–100 MB; each series the learned models take adds about 8 KB.
Detective sets Go's soft memory limit from `GOMEMLIMIT`, the container's limit or the machine's memory, and says when
the heap nears it. The configuration reference's [Memory](configuration.md#memory) section has the sizing.

## Upgrading

1. **Read the release notes.** Until 1.0, a minor release (0.x) may change the configuration or the API; the notes say
   what to change.
2. **Back the database up** ([Backups](#backups)).
3. **Check the new version's configuration:** `detective check` with the new image reads the file as `run` does. An
   unknown or removed setting is an error that names it, so nothing is silently ignored; the learned models' removed
   settings also say what replaced them.
4. **Start the new version.** It updates its tables at start, in one transaction, before it does anything else;
   restarts carry on as above.

Updates to the tables only go forward. To go back to an earlier version, restore the backup taken before the upgrade.

## Backups

Back the database up as you would any other, with your provider's backups or `pg_dump`; the backups hold evidence,
LLM transcripts and people's notes, as the database does. Crash-consistent snapshots of its volume are safe for
PostgreSQL too. What's in the database that can't be read again from the stack: findings, their transcripts and
feedback, and the learned models; the baselines' history can be, at the cost of a slower start.

## Running more than one

One `detective run` per database: a second waits for the first to stop, so a standby can wait for it. Several
Detectives watching the same stack need a database each, and each judges and notifies on its own; give a test instance
`notify.shadow: true` and its own Grafana annotation tags, or turn its annotations off.

## Security

[`SECURITY.md`](../../SECURITY.md) says how to report a vulnerability and how to run Detective safely. In short:
without `server.auth`, Detective trusts everyone who can reach its port, so put it behind `server.auth` and TLS, or an
authenticating reverse proxy, whenever it's reachable beyond a trusted network
([Web UI](web-ui.md#authentication)); credentials come from files and are never logged; and what reaches the LLM is
[redacted](redaction.md) first.
