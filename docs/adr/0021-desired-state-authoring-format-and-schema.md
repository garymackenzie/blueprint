# ADR-0021: Author desired state in YAML, with Go types as the source of the JSON Schema

- **Status:** accepted
- **Date:** 2026-12-02
- **Issue/PR:** #29
- **Plan:** §3.2, §4.3
- **Extends:** ADR-0020

## In plain English

Operators write desired state as YAML files. A mistake is reported with the file, line and column, like a compiler error: `sites/site-0042.yaml:7:5: os.sysctls[vm.swappiness].value: ...`. A published JSON Schema lets editors autocomplete and underline mistakes while typing. Each file says which format version it uses, so the format can change later without breaking old files.

## Context

#29 asks for a versioned JSON Schema, a YAML authoring format and examples. Later, revisions are stored (#30), rendered (#31) and produced by tools (P8), so one canonical form is needed. Constraints:

- Errors must point at a position; "invalid document" is useless in a 300-line file.
- `docs/dependencies.md`: prefer what is already in the module graph; pure Go only.
- The schema and the code must not drift apart.

## Decision

1. **Format.** One or more YAML documents per file, each starting with `apiVersion: desired.blueprint.dev/v1alpha1` and `kind:` (`Global`, `Group`, `Site`, `Cluster`), then `metadata` (`fleet`, `name`, and `site` for a cluster). The canonical stored form is JSON with sorted keys.
2. **Go types are the source of truth.** `pkg/desired` defines the types with `json` tags. Parsing walks the YAML node tree (`go.yaml.in/yaml/v3`, which keeps line and column) against those types, so unknown fields, wrong types and duplicate keys are reported where they are. Semantic checks (enums, version constraints, selectors, label values, lock paths) run on the decoded documents and report through the same position index.
3. **JSON Schema (draft 2020-12) is generated** from the types with `github.com/google/jsonschema-go`, plus the enums and patterns the types can't express, and committed as `schemas/desired/v1alpha1.schema.json`. A test fails when the committed file is stale (`go test ./pkg/desired -update` refreshes it) and checks every example against it. `desired.Schema()` returns the same bytes for the hub and the CLI.
4. **Versioning.** `v1alpha1` may change incompatibly until P2 ends. After that, `v1beta1` and `v1` follow: each new version ships a converter from the previous one in `pkg/desired`, and the hub keeps reading the previous version for at least one release.
5. **Tooling.** `bp desired validate <dir|file>...` parses and validates locally, with no hub, and prints `file:line:col` errors; `bp desired render --site S [--cluster C] [--label k=v]` prints the merged state for one target with the file and line that set each value. Examples live in `examples/desired/`.

## Alternatives considered

- **Hand-written schema:** two sources of truth that drift apart.
- **Validate with the JSON Schema only:** `jsonschema-go`'s validator stops at the first error and reports the schema location, not the position in the document.
- **`sigs.k8s.io/yaml` (already used):** converts YAML to JSON first and loses line numbers.
- **CUE or Jsonnet:** a new language for operators to learn, and a much larger dependency.

## Consequences

- `go.yaml.in/yaml/v3` becomes a direct dependency (already in the graph through `sigs.k8s.io/yaml`), and `github.com/google/jsonschema-go` (already in the graph through the MCP SDK) is also used by `pkg/desired`. Neither is linked into `bp-agent`.
- Editors pick up the schema with a `# yaml-language-server: $schema=...` line.
- A type change means regenerating the schema in the same PR; the stale-schema test enforces it.
