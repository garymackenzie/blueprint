# syntax=docker/dockerfile:1
# Multi-arch image for one Blueprint binary (bp-agent or bp-hub), selected with --build-arg BINARY.
# Go cross-compiles natively on the build platform; no emulation is needed.

ARG GO_VERSION=1.27.4
ARG NODE_VERSION=22.23.5

# The hub's web UI (ADR-0015), built once on the build platform and embedded
# into bp-hub. Install scripts are off; the lockfile pins every package.
FROM --platform=$BUILDPLATFORM node:${NODE_VERSION}-alpine AS ui
WORKDIR /web
COPY web/package.json web/package-lock.json web/.npmrc ./
RUN npm ci --ignore-scripts --no-audit
COPY web/ ./
RUN npm run build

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
COPY --from=ui /internal/hub/webui/dist/ ./internal/hub/webui/dist/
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
