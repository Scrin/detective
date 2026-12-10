# Development

How to build, test and change Detective. [`CONTRIBUTING.md`](../../CONTRIBUTING.md) says how to send a change, and
[Architecture](architecture.md) where things are in the code.

## What you need

Go 1.27, and PostgreSQL's server binaries (15 or newer) for the store's tests: they start a throwaway cluster of their
own, listening only on a Unix socket, from `initdb` on `PATH` or under `/usr/lib/postgresql/<version>/bin`. To use a
running server instead, set `DETECTIVE_TEST_POSTGRES` to a connection string where the tests may create databases, as
CI does. No Docker needed for tests: the connection tests run in-process TLS servers that demand mTLS, Basic and
Bearer auth, and the detection scenarios run against an in-process synthetic stack.

For a stack to look at, [`deploy/dev/compose.yaml`](../../deploy/dev/compose.yaml) runs `grafana/otel-lgtm`,
`detective inject` pushing a synthetic shop's logs, metrics and traces with a fault every half hour, and Detective
watching it. CI runs the same pieces as integration tests: the injector's faults must be found through real Loki
queries.

## Checks

CI runs the same commands, so passing them locally predicts CI:

```sh
go build ./...
go test -race -shuffle=on ./...
golangci-lint run
golangci-lint fmt
go tool govulncheck ./...
go tool actionlint            # after editing .github/workflows
```

The tests in `internal/config` also check the docs: the configuration reference must describe every setting and
shipped signal, the metrics reference every metric and its labels, the pages that name the parts of something every
one of them (alert rules, commands, API routes, packages, the Status page's problems), and every relative link in the
markdown must lead to a file and a heading that exist. A change updates the docs that describe it, in the same commit;
[`CLAUDE.md`](../../CLAUDE.md) maps the code to its pages. They check the Kubernetes manifests too
(`TestKubernetesManifests`): each kustomization names files that exist, none a directory it's inside (kustomize
refuses the cycle), their `detective.yaml` loads, the container's
port, probes, user and mounts match the image and the configuration, the Secret's instructions cover every file the
configuration reads, and the PrometheusRule is `deploy/prometheus/detective-rules.yaml`'s rules.

Links to other sites are checked once a week by the Links workflow, which runs `TestExternalLinks` with
`DETECTIVE_TEST_EXTERNAL_LINKS=1`; it's skipped otherwise, as tests run without the network.

## The web UI

The web UI is a Vite, React, TypeScript and Tailwind project in [`web/`](../../web/), built to static files that
`go build -tags embed` puts into the binary; the image always has it. A plain `go build` has no UI and needs no Node;
the UI needs the Node version in [`web/.nvmrc`](../../web/.nvmrc). To work on the UI, run the API over a store and
Vite's dev server, which proxies `/api` to it and reloads as you edit:

```sh
go run ./cmd/detective serve -store postgres://…   # the API over a store, on server.listen, by default :8080
cd web && npm ci && npm run dev                     # the UI at http://localhost:5173

npm run check                  # eslint, prettier, tsc
npm test                       # vitest, against the API's golden responses in internal/webapi/testdata
npm run build                  # into internal/webui/dist, with the web UI's third-party notices
go run ./internal/tools/notices # the Go modules' notices, in front of the web UI's
go build -tags embed ./cmd/detective
```

The third-party notices, `third-party-notices.txt`, are built in two parts: `npm run build` writes the web UI's
packages, and `go run ./internal/tools/notices` puts Go itself and the Go modules in front of them before
`go build -tags embed`. The web UI serves the file, and the image carries it beside the licence.

## Branches and releases

- **`dev`** is where development happens: open pull requests against it. CI builds every push to it as the `edge`
  image.
- **`main`**, the default branch, holds the releases and the next one's candidate. It moves only forward, to a `dev`
  commit that has been tried, and CI builds it as the `rc` image; a fix to the candidate or to a release goes on
  `main` first and is then merged into `dev`.
- **A release** is a `v*` tag on `main`, such as `v0.2.0`: CI builds the image (`v0.2.0` and the release line `0.2`)
  and the GitHub release, and refuses a tag on a commit that isn't on `main`.

[Operations](operations.md#the-image) lists the image tags.

## Conventions

[`CLAUDE.md`](../../CLAUDE.md) holds the conventions, written for coding agents and meant for people too;
`CONTRIBUTING.md` lists the ones most often missed.
