# ADR-0005: Ship one static agent binary with `node` and `cluster` modes

- **Status:** accepted
- **Date:** 2026-11-27
- **Plan:** §3.1, §3.9

## Context

Blueprint must manage firmware and OS even when Kubernetes is down, and manage Kubernetes resources from inside the cluster. It must also run comfortably on Raspberry Pi-class arm64 hardware.

## Decision

One Go binary, `bp-agent`, built with `CGO_ENABLED=0`, with subcommands `node` (systemd service on each host) and `cluster` (Deployment in `blueprint-system`). The two modes share tunnel, MCP, envelope-verification, policy and spool code.

## Consequences

One artefact to build, sign and distribute per architecture. Each mode must keep to the footprint budget, so mode-specific dependencies (client-go for `cluster`, Redfish and OS drivers for `node`) must not inflate the other's memory use at runtime. We'll watch binary size and RSS in CI and revisit (split binaries) if the shared binary grows too large.
