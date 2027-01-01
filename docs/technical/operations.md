# Operations

Running Detective day to day: the image, its store, restarts, memory, upgrades and backups. The
[quickstart](../quickstart.md) sets it up with Docker Compose; [Observability](observability.md) covers watching it.

## The image

The image runs `detective run` by default, as UID 65532 with no shell, on amd64 and arm64. It writes nothing to disk,
so it runs with a read-only root, no volume, no capabilities and no privilege escalation, as the quickstart's Compose
file has it; CI runs every image that way. Secret files must be readable by that UID; for files only you can read,
such as a `0600` key, run it as your own user (`--user "$(id -u):$(id -g)"`, or `user:` in Compose).

Images are tagged by release (`v0.2.0`), by release line (`0.2`) and by commit (`sha-…`); `rc` is the newest commit on
`main`, the next release's candidate, and `edge` the newest on `dev`, where development happens. Run a release or a
release line; `rc` and `edge` are for trying what's next.

## Kubernetes

[`deploy/kubernetes/base`](../../deploy/kubernetes/base/kustomization.yaml) is a
[kustomize](https://kubectl.docs.kubernetes.io/references/kustomize/) base, which `kubectl` builds itself:

- **What's in it:** a Deployment of one replica, recreated on an upgrade rather than rolled, as there's one
  `detective run` per database; hardened as the image allows: not root, a read-only root, no capabilities, no
  service-account token. A Service on port 8080 for `/metrics`, the API and web UI, and the learned models' pushes. The
  configuration, `detective.yaml` and the system card, as a ConfigMap whose name changes with its content, so a change
  restarts the pod.
- **Secrets:** a Secret named `detective` that you create, its files mounted at `/run/secrets`
  ([how](../../deploy/kubernetes/secrets.example/README.md)). Updating it rotates them without a restart.
- **To try it:** create the Secret, edit `deploy/kubernetes/base/detective.yaml`, and
  `kubectl apply -k deploy/kubernetes/example`, which adds a PostgreSQL of its own. Check every connection with
  `kubectl -n detective exec deploy/detective -- detective check --config /etc/detective/detective.yaml`.
- **In production:** a kustomization of your own, with `namespace:` set (the components' objects take it from there),
  that takes `deploy/kubernetes/base` as a resource, with your configuration
  and a managed PostgreSQL or an operator's rather than the example's ([The store](#the-store)), and your cluster's kind
  of ingress in front, with `server.auth` or an authenticating proxy ([Web UI](web-ui.md#authentication)): none is
  included, as clusters differ. `components/prometheus-operator` adds a ServiceMonitor and a PrometheusRule with the
  shipped alert rules.
- **Memory:** the limit is 512 MiB, of which Detective takes 90% as its soft limit ([Memory](#memory)). With the
  learned models, add about 8 KB a series modelled.
- **Health:** `/healthz` answers 503 once no evaluation has run for 10 minutes; the liveness probe restarts the pod
  after three more minutes of it.
- **Upgrading:** the image's tag is the release line in `kustomization.yaml`; follow [Upgrading](#upgrading). The old
  pod stops before the new one starts.

## The store

The store is a PostgreSQL database (15 or newer) of Detective's own: candidates, findings, feedback, log templates and
the history saved for restarts. Detective itself keeps nothing on disk, so the container needs no volume; back up the
database instead. The [configuration reference](configuration.md#store) has the settings.

- **A database of its own:** give Detective a database and a role that owns it, reachable only by Detective. It
  creates and updates its tables when it starts. The database holds evidence, LLM transcripts and people's notes,
  and so do its backups.
- **One runner per database:** `detective run` holds a lock on its database while it runs. A second `run` on the
  same database waits, logging whose the lock is, and starts when the first stops, so a restart that briefly runs
  the old and the new side by side needs nothing special. `serve`, `findings`, `feedback`, `eval` and `investigate`
  use the database alongside a running Detective; `backtest` and `investigate` use it when `store.url` is set.
- **Waiting for the database:** when the database can't be reached at start, `run` serves `/healthz` and
  `/metrics`, logs why, and tries again until it can, instead of exiting.
- **Checking it:** `detective check` connects as `run` would and reports TLS, the database, the server's version,
  whether Detective's tables are there or can be created, and whether a Detective runs on it. It changes nothing.
- **Passwords on the way:** a password that goes to a host beyond a private network without TLS that verifies the
  server (`sslmode` `disable`, `allow`, `prefer` or `require`) gets a warning from `check` and `run`, and shows
  under Problems now on the Status page.
- **Connections:** every connection names itself `detective/<version> <command>` in `application_name`, so the
  database's own views show which Detective is connected, and limits a statement to 30 seconds and a wait for a lock
  to 10, so a stuck database fails a call instead of stalling an evaluation. A URL can set others, such as
  `statement_timeout=60s`.

## Restarts

Detective saves each signal's baseline history in its store (every 6 hours and when it stops), and what it learned of
its log templates' usual rates (every 10 minutes and when it stops). A restart reads only what's newer, instead of two
weeks of history from the metrics store and Loki and a day of log lines.

- A signal's history saved with other settings, such as a changed query or entity label lists of the signal's own
  source, is read again whole; so is all of it when the store is empty. Another source's label lists don't count: a
  log signal's history stays when only the metrics' lists change. On a stack with about 1,700 series of two weeks, the
  saved history is at most about 20 MB.
- Adding, changing or removing a [scope](configuration.md#scopes) keeps the rates learned from the others. The start
  after it reads the last day of log lines of the new or changed scopes only, and the week before builds up as
  Detective runs: until then, an error they have most weeks but not that day can look new. Changed label lists for
  Loki name other entities, so then the last day of every scope is read. The first start with a version after v0.6.0
  keeps the rates only when the scopes are the same as before; change them at a later one.
- Apart from the very first start, which reads a week of log lines, a start rests as long after each request for log
  lines as the request took, to leave Loki time for others.
- Upgrading from v0.4.0 to a version after v0.5.0 reads the history whole once; upgrading to v0.4.1 or v0.5.0 first
  avoids it. From v0.3.0 or earlier, it's read whole once either way.
- A stop in the middle of an evaluation ends its reads, and gives it 3 seconds to save, show and send what it found:
  the next start doesn't evaluate that time again. If that's too short, as when the database hangs, it logs
  `evaluation cut short by the stop`, and a problem it hadn't saved is found again only if it still holds.
- After that, a stop saves the state above, which takes several seconds with many learned models. Docker kills a
  container 10 seconds after asking it to stop, which is like a crash: give it longer (`stop_grace_period` in Compose).
- The detectors' state is saved with the history, so a signal open at the stop stays open after the restart, under the
  looser condition for staying open rather than the one for opening, and candidates open at the stop carry on with
  their findings and annotations.
- A signal whose state wasn't saved, as after a crash, ends at the stop; when it opens again within 30 minutes, it
  joins its candidate instead of starting another, and only that one: though it starts anew, near whatever else began
  just after the restart, it draws nothing else into its candidate.
- With `alerts.enabled`, the alerts firing are taken back from the store; those in candidates go on in them
  ([Investigating alerts](alerts.md#restarts-and-the-store)).
- The error patterns the [trace detector](detection.md#traces) knows are saved with the log templates' rates, and
  taken back, unless its query or your masks changed; a first start reads the days Tempo still holds instead, a few
  dozen queries. Its open signals go on too, in their candidates or still waiting for one, and so does the day's count
  for `detect.traces.open.max_per_day`.
- Either way a restart doesn't triage, annotate or notify the same problem twice. A candidate whose signals don't come
  back in that time ends at the stop, and one that had already gone quiet ends where it did, as without the restart.
- Findings keep their alerts' state: an alert resolved early stays resolved, and the daily cap
  (`notify.alertmanager.max_per_day`) counts the notifications of the 24 hours before the restart too.

The learned models are saved and restored too ([Learned models](learned-models.md#how-it-works)).

## Memory

Detective sets Go's soft memory limit when it starts, so the collector runs harder as the heap nears it, rather than
letting the heap grow to twice what's live: [`GOMEMLIMIT`](https://pkg.go.dev/runtime#hdr-Environment_Variables) when
it's set; otherwise 90% of the container's memory limit (cgroup v2's `memory.max`, or v1's `memory.limit_in_bytes`, the
lowest of its control group's and its parents'); otherwise 90% of the machine's memory. The other 10% is for memory Go
doesn't count or hasn't returned yet. The `starting` log line and `detective_memory_limit_bytes` say which it took. The
limit never refuses memory: below it nothing changes, near it the collector spends more CPU, and if what's live outgrows
it, the heap passes it until the container or the machine stops Detective. On a machine shared with other services the
machine's limit doesn't protect them: give Detective a container limit of its own, or set `GOMEMLIMIT`.

So the limit doesn't size Detective; the memory it's given does. Without the learned models Detective needs about
60–100 MB. Each series the learned models take adds about 8 KB until it has sent nothing for
`metricml.forget_after`, a day by default: count the series replaced in a day, such as containers recreated, with
those sending, up to `metricml.push.max_series` in all. Give Detective memory with room above that, and the limit
holds it there. Measured on synthetic series shaped like a typical stack's; labels and
scrape intervals move the numbers:

| Series | Running | Container limit |
|---|---|---|
| 1,000 | ~70 MB | 256 MB |
| 15,000 | ~180 MB | 512 MB |
| 50,000 | ~450 MB | 1.25 GB |
| 100,000 | ~0.85 GB | 2 GB |

The Status page says when the heap left after a collection (`go_gc_heap_live_bytes`) passes 80% of the limit, and the
shipped rule `DetectiveMemoryNearlyFull` alerts on it: send fewer series (Prometheus's
[`write_relabel_configs`](https://prometheus.io/docs/prometheus/latest/configuration/configuration/#remote_write), or
[`metricml.push.max_series`](configuration.md#metricml)), or give Detective more memory.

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

Back the database up as you would any other, with your provider's backups or
[`pg_dump`](https://www.postgresql.org/docs/current/app-pgdump.html); the backups hold evidence,
LLM transcripts and people's notes, as the database does. Crash-consistent snapshots of its volume are safe for
PostgreSQL too. What's in the database that can't be read again from the stack: findings, their transcripts and
feedback, and the learned models; the baselines' history can be, at the cost of a slower start.

## Running more than one

One `detective run` per database: a second waits for the first to stop, so a standby can wait for it. Several
Detectives watching the same stack need a database each, and each judges and notifies on its own; give a test instance
`notify.shadow: true` and its own Grafana annotation tags, or turn its annotations off
([`notify`](configuration.md#notify)).

## Security

[`SECURITY.md`](../../SECURITY.md) says how to report a vulnerability and how to run Detective safely. In short:
without `server.auth`, Detective trusts everyone who can reach its port, so put it behind `server.auth` and TLS, or an
authenticating reverse proxy, whenever it's reachable beyond a trusted network
([Web UI](web-ui.md#authentication)); credentials come from files and are never logged; and what reaches the LLM is
[redacted](redaction.md) first.
