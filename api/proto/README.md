# api/proto

Protobuf definitions for Blueprint. The generated Go code lives in `api/gen/go` and is committed, so a plain `go build` needs no protobuf tooling.

| Package | Purpose | Status |
|---|---|---|
| `blueprint.agent.v1alpha1` | Agent⇄hub tunnel frames (ADR-0002, ADR-0007) | pre-stable |
| `blueprint.relay.v1alpha1` | Site relay tunnel and LAN preamble (ADR-0019) | pre-stable |

## Workflow

```bash
make tools           # installs pinned buf + protoc-gen-go into ./bin/tools
make proto           # buf lint + regenerate api/gen
make proto-check     # CI: fails if committed generated code is stale
make proto-breaking  # CI: fails on breaking changes against origin/main
```

Edit the `.proto`, run `make proto`, and commit both the `.proto` and the regenerated code in the same PR.

## Compatibility rules

1. **The package name carries the major version** (`…v1alpha1`, later `…v1`, `…v2`). The protocol ID negotiated in `Hello`/`HelloAck`, and used as the WebSocket subprotocol, is the package name, e.g. `blueprint.agent.v1alpha1`.
2. **Never reuse a field number or name.** When removing a field, add it to `reserved` (number *and* name).
3. **Never change a field's type or number**, or move a field into or out of a `oneof`.
4. **Adding fields, messages, enum values and `oneof` cases is compatible.** Receivers must ignore unknown fields, and treat unknown enum values as `*_UNSPECIFIED`.
5. **`buf breaking` runs in CI** against `origin/main` (`FILE` rules).
   - While the package is `v1alpha1`, a deliberate breaking change is allowed. The PR must say so, explain why, and confirm that agents and hub are deployed together.
   - Once `v1` exists, breaking changes need a new major package, with the hub supporting both majors during the agent roll-out.
6. **Hub preference wins negotiation:** the hub picks the first protocol in its own supported list that the agent offered (`internal/protocol.Negotiate`).
7. **Identity segments** (`fleet`, `site`, `cluster`, `node`) are DNS-1123 labels, so they're safe as NATS subject tokens, Postgres partition keys and SPIFFE path segments (`internal/protocol.ValidateIdentity`).
8. **Resource bodies are JSON** in `Resource.json` (ADR-0007). Their schemas are versioned by `ResourceKey.kind`/`api_version`, not by this protocol.
9. **Compression is the transport's job:** WebSocket `permessage-deflate` with no context takeover (ADR-0007). Messages carry no compression fields.
