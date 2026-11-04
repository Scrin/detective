# syntax=docker/dockerfile:1

# The build runs on the builder's own platform and cross-compiles, so arm64 images build fast without emulation.
FROM --platform=$BUILDPLATFORM golang:1.27.3-trixie@sha256:c65ecfe613b539ac74c62a4c3b2c27e8f8a6076384c8f27e8a3c0f3be17cc385 AS build
ARG TARGETOS TARGETARCH
ARG VERSION=dev
ARG REVISION=
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
    -ldflags="-s -w -X github.com/Scrin/detective/internal/version.Version=${VERSION} -X github.com/Scrin/detective/internal/version.Revision=${REVISION}" \
    -o /out/detective ./cmd/detective
# The image has no shell to create the data directory with, so it's made here and copied with its owner.
RUN mkdir -p /out/data

# Static, nonroot (UID 65532), no shell; it carries a CA bundle and tzdata.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:18f4cc26c9ffa7f20a359298be7deadac5c607c8e03a02b8119f1a5fc2f82c99
COPY --from=build /out/detective /usr/bin/detective
COPY --from=build --chown=65532:65532 /out/data /data
USER 65532:65532
WORKDIR /etc/detective
EXPOSE 8080
HEALTHCHECK --interval=1m --timeout=10s CMD ["/usr/bin/detective", "healthcheck", "--config", "/etc/detective/detective.yaml"]
ENTRYPOINT ["/usr/bin/detective"]
CMD ["run", "--config", "/etc/detective/detective.yaml"]
