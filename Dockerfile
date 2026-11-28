# syntax=docker/dockerfile:1
# Multi-arch image for one Blueprint binary (bp-agent or bp-hub), selected with --build-arg BINARY.
# Go cross-compiles natively on the build platform; no emulation is needed.

ARG GO_VERSION=1.27.4

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION} AS build
ARG BINARY
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=none
ARG DATE=unknown
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
RUN test -n "$BINARY" && \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
      -ldflags "-s -w \
        -X github.com/garymackenzie/blueprint/internal/version.Version=${VERSION} \
        -X github.com/garymackenzie/blueprint/internal/version.Commit=${COMMIT} \
        -X github.com/garymackenzie/blueprint/internal/version.Date=${DATE}" \
      -o /out/app ./cmd/${BINARY} && \
    mkdir -p /out/state

# distroless/static: CA certificates, tzdata and a non-root user; no shell, no package manager.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/app /usr/local/bin/app
# Writable state directory (e.g. the hub's lab CA), owned by the runtime user so
# a volume mounted here starts with the right ownership.
COPY --from=build --chown=65532:65532 /out/state /var/lib/bp-hub
USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/app"]
