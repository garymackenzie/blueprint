// Package invariants evaluates the invariant library (issue #32,
// ADR-0025): rules that must always hold over a target's observed state,
// such as "Secure Boot is enabled" or "no privileged pods".
//
// Rules are built-in Go code with typed params. Each enabled rule gives a
// Result: pass, fail or unknown, with evidence and a severity. Missing or
// unreadable data is unknown, never pass.
//
// The package is pure: it reads observed state through a View, does no
// I/O, reads no clock and never calls a model (ADR-0003, CLAUDE.md
// invariant 1); depguard's deterministic-core rule covers it. Observed
// bodies are untrusted (invariant 7): rules decode them into small typed
// structs, and anything malformed is unknown, never a panic.
package invariants
