# syntax=docker/dockerfile:1

# The web UI is plain files, so it's built once, on the builder's own platform, for every architecture. Its build
# type-checks the tests too, which load the API's golden responses.
FROM --platform=$BUILDPLATFORM node:26.12.1-trixie-slim@sha256:94816674c62774da0d099a947bf4613b9e1972a2733abd0d0cd80e795f8411d0 AS web
WORKDIR /src/web
COPY web/package.json web/package-lock.json web/.npmrc ./
RUN --mount=type=cache,target=/root/.npm npm ci
COPY web ./
COPY internal/webapi/testdata /src/internal/webapi/testdata
RUN npm run build

# The build runs on the builder's own platform and cross-compiles, so arm64 images build fast without emulation.
FROM --platform=$BUILDPLATFORM golang:1.27.5-trixie@sha256:0927a69e8e51ee2a7c8a9eebd81faf0dc9b363f3192a7e84f8c9b41635565f3c AS build
ARG TARGETOS TARGETARCH
ARG VERSION=dev
ARG REVISION=
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal
COPY --from=web /src/internal/webui/dist ./internal/webui/dist
# The third-party notices: the Go modules built in, put in front of the web UI's packages, which its build listed.
# The binary embeds them with the web UI; the image also carries them beside the licence.
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    go run ./internal/tools/notices
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -tags embed \
    -ldflags="-s -w -X github.com/Scrin/detective/internal/version.Version=${VERSION} -X github.com/Scrin/detective/internal/version.Revision=${REVISION}" \
    -o /out/detective ./cmd/detective

# Static, nonroot (UID 65532), no shell; it carries a CA bundle and tzdata.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:18f4cc26c9ffa7f20a359298be7deadac5c607c8e03a02b8119f1a5fc2f82c99
LABEL org.opencontainers.image.licenses="GPL-3.0-or-later"
COPY LICENSE /usr/share/doc/detective/LICENSE
COPY --from=build /src/internal/webui/dist/third-party-notices.txt /usr/share/doc/detective/third-party-notices.txt
COPY --from=build /out/detective /usr/bin/detective
USER 65532:65532
WORKDIR /etc/detective
EXPOSE 8080
HEALTHCHECK --interval=1m --timeout=10s CMD ["/usr/bin/detective", "healthcheck", "--config", "/etc/detective/detective.yaml"]
ENTRYPOINT ["/usr/bin/detective"]
CMD ["run", "--config", "/etc/detective/detective.yaml"]
