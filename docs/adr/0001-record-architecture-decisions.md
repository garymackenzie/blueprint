# ADR-0001: Record architecture decisions as ADRs

- **Status:** accepted
- **Date:** 2026-11-27

## Context

Blueprint is built over many sessions by people and AI assistants that don't share memory. Without a written record, decisions get re-argued or quietly drifted from.

## Decision

Record significant, hard-to-reverse decisions as short ADRs in `docs/adr/`, numbered sequentially and using `0000-template.md`. An ADR lands in the same PR as the change it justifies. Superseded ADRs stay in place with their status updated.

## Consequences

Contributors (and Claude, via `CLAUDE.md`) read the ADRs before changing affected areas. Reviewers ask for an ADR when a PR makes a decision that isn't recorded.
