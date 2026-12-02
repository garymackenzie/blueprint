// Package desired defines the layered desired-state model (issue #29,
// ADR-0020, ADR-0021): the document types, YAML parsing with positions,
// validation, and merging the scopes that apply to a cluster.
//
// It is deterministic, does no I/O and must never call a model (ADR-0003,
// CLAUDE.md invariant 1); depguard's deterministic-core rule covers it.
package desired
