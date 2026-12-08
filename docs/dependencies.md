# Approved dependencies

Adding a dependency means adding a row here, with a justification, in the same PR. Prefer the standard library. Reject anything that needs CGO (agents are static binaries), is unmaintained, or adds significant size to `bp-agent`.

| Module | Used by | Why |
|---|---|---|
| Go standard library (`log/slog`, `net/http`, `crypto/*`, `encoding/json`, `testing`) | all | Default choice |
| `golang.org/x/sync` (`errgroup`) | all | Structured goroutine lifetimes |
| `google.golang.org/protobuf` v1.36.12 | agent, hub | Wire protocol types (ADR-0007, #14) |
| `github.com/jackc/pgx/v5` v5.13.0 | hub | Postgres driver + pool (#15) |
| `github.com/prometheus/client_golang` v1.25.0 | hub only | Metrics; the agent uses hand-rolled exposition to protect its footprint (#15/#16) |
| `github.com/google/go-cmp` | tests | Readable diffs in table tests |
| `github.com/coder/websocket` v1.8.15 | agent, hub | Agent tunnel (ADR-0009): small, context-aware, permessage-deflate without context takeover |
| `github.com/nats-io/nkeys` v0.4.16 | hub tests | Makes nkeys for the NATS authentication tests (ADR-0018); already required by nats.go, so nothing new is built in |
| `github.com/nats-io/nats.go` v1.56.0 | hub only | Agent events and routing across gateway replicas, JetStream KV (ADR-0004, ADR-0009); the official client, pure Go |
| `k8s.io/client-go`, `k8s.io/apimachinery` v0.37.2 (and `k8s.io/klog/v2`, client-go's logger, routed to `slog`) | cluster agent | Read-only cluster watch (ADR-0011): informers built from `tools/cache` plus the dynamic and metadata clients; never `informers`, `kubernetes` or `discovery`, which link every typed API (+18 MB) |
| `golang.org/x/term` | `bp` CLI | `bp login` reads the API token without echoing it (#27); the Go team's module, already in the graph via client-go |
| `sigs.k8s.io/yaml` | node agent, `bp-sim` | Reading k3s/RKE2 `config.yaml` for the OS inventory (#24), and the drift scenario catalogue with unknown keys refused (`internal/sim/scenario`, #37); already in the module graph through apimachinery, tiny, pure Go |
| `go.yaml.in/yaml/v3` v3.0.5 | hub, `bp` CLI (`pkg/desired`) | Parsing desired-state YAML with line and column for every field (ADR-0021); `sigs.k8s.io/yaml` converts to JSON first and loses positions. Already in the module graph through `sigs.k8s.io/yaml`, pure Go; not linked into `bp-agent` |
| `golang.org/x/crypto` (`acme/autocert`) v0.59.0 | hub only | Let's Encrypt for the hub certificate (ADR-0008 `letsencrypt` mode): the Go team's ACME client, TLS-ALPN-01, no CGO |
| `github.com/modelcontextprotocol/go-sdk` v1.9.0 (and its `github.com/google/jsonschema-go`, `github.com/yosida95/uritemplate/v3`, `github.com/segmentio/encoding` and `asm`, `golang.org/x/oauth2`) | agent, hub | MCP tools over the tunnel (ADR-0016, #21): the official SDK; pure Go plus Go assembly, no CGO (builds for arm64); +1.8 MB on `bp-agent` |
| `github.com/go-git/go-git/v5` v5.19.4 (and its `go-billy`, `gcfg`, `ProtonMail/go-crypto`, `cloudflare/circl`, `pjbgf/sha1cd`, `emirpasic/gods`, `cyphar/filepath-securejoin`, `sergi/go-diff`, `kevinburke/ssh_config`, `skeema/knownhosts`, `xanzy/ssh-agent`, `jbenet/go-context`, `golang/groupcache`, `gopkg.in/warnings.v0`) | hub only | Opt-in Git sync of desired-state revisions (ADR-0023, #30): fetch, read trees and push over HTTPS with objects in memory, and OpenPGP commit signing. Pure Go; the hub image is distroless with no `git` binary, and forge APIs would mean one adapter per forge. About +0.5 MB on `bp-hub` (measured with `-s -w`); never linked into `bp-agent` (depguard). v6 is still in beta |
| `github.com/google/jsonschema-go` v0.4.3 (direct) | hub, `bp` CLI (`pkg/desired`) | Generating the desired-state JSON Schema (draft 2020-12) from the Go types, and checking the examples against it (ADR-0021). Already in the graph (and in `bp-agent`) through the MCP SDK, pure Go; `pkg/desired` itself is not linked into `bp-agent` |

### Web UI (`web/`, ADR-0015)

Exact versions in `web/package.json` and the lockfile; installed with `npm ci --ignore-scripts`; `npm audit` in CI.

| Package | Kind | Why |
|---|---|---|
| `react`, `react-dom` | runtime | UI components |
| `react-router` | runtime | Pages and links |
| `@tanstack/react-query` | runtime | Data fetching, caching and live refresh (polling) |
| `d3-geo`, `topojson-client`, `world-atlas` | runtime | Bundled world map (no tiles, no third-party hosts) |
| `lucide-react` | runtime | Icons |
| `clsx` | runtime | Class names |
| `vite`, `@vitejs/plugin-react`, `typescript` | build | Bundling and type checking |
| `tailwindcss`, `@tailwindcss/vite` | build | Styling |
| `vitest`, `@testing-library/react`, `@testing-library/jest-dom`, `jsdom` | test | UI tests |
| `@types/*` | build | Type definitions |

## Pre-approved for upcoming phases (add a row when first used)

| Module | Phase | Why |
|---|---|---|
| `github.com/klauspost/compress` (zstd) | P1 | Delta compression, pure Go |
| `google.golang.org/grpc` | P0/P1 | Public hub API |
| `github.com/open-policy-agent/opa` (rego) | P3 | Policy engine. Invariants are built-in Go rules (ADR-0025); a user-defined rule language is chosen with the policy engine |
| `github.com/stmcginnis/gofish` | P6 | Redfish client. Measured for #25 (ADR-0017): not used for the read-only inventory, which needs six GETs; look again for P6 updates |
| `github.com/anthropics/anthropic-sdk-go` | P3 | Default model provider (hub only, never agent) |
| `helm.sh/helm/v4` (library) | P2/P4 | Chart rendering and releases (hub + cluster agent) |

## Tools (not linked into binaries)

| Tool | Pinned version | Where pinned |
|---|---|---|
| Go | 1.27.4 | `go.mod` (CI reads it via `setup-go`), `Dockerfile` |
| `golangci-lint` | v2.15.0 | `.github/workflows/ci.yml` |
| `govulncheck` | v1.10.0 | `Makefile` (`GOVULNCHECK_VERSION`) |
| `buf` | v1.75.0 | `Makefile` (`BUF_VERSION`) |
| `protoc-gen-go` | v1.36.12 | `Makefile` (`PROTOC_GEN_GO_VERSION`); must match the `google.golang.org/protobuf` version in `go.mod` |
| Node.js | 22.23.5 | `web/.nvmrc`, `Dockerfile` (`NODE_VERSION`); web UI only (ADR-0015) |
| `kind` | v0.33.0 | `.github/workflows/ci.yml` |
| `k3d` | v5.9.0 | `Makefile` (`K3D_VERSION`, `make tools-k3d`); dev fleet only |
| `helm` (CLI) | v3 or v4 | Runner's preinstalled helm in CI; charts use `apiVersion: v2` (both) |
| DMTF Redfish Mockup Server (Python; with `requests`, `grequests`, `multipart`) | 1.3.0 | `scripts/redfish-mockup.sh` (CI job `redfish-mockup`, #25); test only |
| Container base | `gcr.io/distroless/static-debian12:nonroot` | `Dockerfile` |

Later: `gotestsum` (optional). The local tools must be built with the same Go version as `go.mod`, or `golangci-lint` and `govulncheck` refuse to analyse the code.
