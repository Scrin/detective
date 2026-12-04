# Contributing

Thanks for wanting to help. Bug reports, findings that were wrong or missed, and patches are all welcome.

## Before you start

- **Bugs:** open an issue with Detective's version (`detective version`, or the web UI's header), what you expected
  and what happened, and the relevant log lines and configuration, with secrets, hosts and names removed.
- **Larger changes:** open an issue first to talk about the approach, so the work fits where Detective is going.
- **Security issues:** don't open an issue; see [SECURITY.md](SECURITY.md).

## Making a change

[Development](docs/technical/development.md) sets up the tools. CI runs the same checks, so if these
pass locally, CI should too:

```sh
go build ./...
go test -race -shuffle=on ./...
golangci-lint run
golangci-lint fmt
go tool govulncheck ./...
go tool actionlint            # after editing .github/workflows

cd web && npm ci
npm run check                 # eslint, prettier, tsc
npm test
npm run build
```

The conventions are in [CLAUDE.md](CLAUDE.md), written for coding agents and meant for people too. The ones most
often missed:

- **A generic product:** no names, hosts, labels or tools from your own deployment in code, docs, tests or examples.
  Use `example.com` hosts and made-up services.
- **Time** comes from `internal/clock`, never `time.Now()`, so backtests can replay history.
- **Every outbound connection** goes through `internal/conn`, so it gets `http_config` auth and TLS.
- **Text for the LLM** goes through `internal/redact` first.
- **Detection, prompt and verifier changes** are checked against the scenarios and, before they're kept, a backtest
  over real history; a changed prompt gets a new version.
- **A decision gets a counter**, and every metric a row in `docs/technical/metrics.md`; an API change updates its golden file,
  `web/src/api/types.ts` and the views that show it.
- **The docs in the same change:** a change updates the pages that describe it; `CLAUDE.md`'s Documentation section
  maps the code to them.
- **British spelling** in comments and user-facing text, and error text that says what failed and what to change.

Keep a change to one thing, with tests. The commit message says what changed and why, in plain words.

Open the pull request against `dev`, where development happens. `main` holds the releases and the next one's
candidate; only a fix to those goes against `main`.

## Sign-off and licence

Detective is licensed under the GNU General Public License, version 3 or later. By contributing, you agree that
your contribution is licensed the same way.

Sign off each commit (`git commit -s`), which adds a `Signed-off-by` line with your name and email. It certifies
the [Developer Certificate of Origin](https://developercertificate.org/): that you wrote the change, or otherwise
have the right to submit it under the project's licence.
