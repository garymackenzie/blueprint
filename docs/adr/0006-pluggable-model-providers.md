# ADR-0006: Pluggable model providers, Anthropic by default

- **Status:** accepted
- **Date:** 2026-11-27
- **Plan:** §4.1

## Context

Most deployments will use the Anthropic API from the hub, but some customers need a local AI factory exposing an OpenAI-compatible endpoint.

## Decision

The hub talks to models through a `ModelProvider` interface with two adapters: Anthropic (default; uses prompt caching, structured outputs, adaptive thinking and batch) and OpenAI-compatible (chat completions + tool calling against a configurable base URL). Correctness and safety never depend on provider-specific features. A provider/model can only be enabled after passing the planner test suite.

## Consequences

The planner prompt and tool schemas must work on both. Provider-specific optimisations (caching, batch) are used where available and skipped where not. Each adapter has its own test-suite results tracked in CI.
