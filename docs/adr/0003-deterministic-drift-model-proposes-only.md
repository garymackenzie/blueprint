# ADR-0003: Detect drift deterministically; the model only proposes

- **Status:** accepted
- **Date:** 2026-11-27
- **Plan:** §1 principles, §3.4, §4.2

## Context

A model deciding *whether* drift exists would be non-repeatable, expensive at 20k sites, and hard to audit. A model with direct write access is an unacceptable risk, especially since cluster data (annotations, logs) can carry prompt-injection attempts.

## Decision

- Drift is a structural diff plus invariant checks, computed in code.
- The model is used only to plan remediation for drift code has already found, and to propose desired-state changes. During planning it has read-only tools plus `propose_plan` / `propose_change`.
- Risk class is computed by code from what each step does. Approval is decided by policy and labels.
- Execution happens only from an approved plan via signed action envelopes, which agents verify and can refuse under local policy.

## Consequences

The worst a bad model output (or a successful injection) can do is produce a bad *proposal*, which validation, dry-runs, policy and review catch. Planning quality can vary by model/provider without affecting safety. We must build and maintain the drift engine, risk scorer and policy engine ourselves.
