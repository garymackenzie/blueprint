# ADR-0014: Hub access: four roles, fleet scopes and operator API tokens

- **Status:** accepted
- **Date:** 2026-12-01
- **Issue/PR:** #27 (PR 1 of 4: access; then the read API, the web UI and the CLI)
- **Plan:** §5

## In plain English

People and tools reach the hub with an **API token**: a long random password that names who it's for, what they may do, and which fleets they may see. The hub keeps only a fingerprint of each token, so a leaked database doesn't leak working tokens.

There are four levels: **viewer** (look), **operator** (start changes), **approver** (approve plans) and **admin** (manage access and machine registration). Each level includes the ones below it.

The very first admin token is created on the hub machine itself, with `bp-hub admin-token create`. After that, admins create tokens for others with `bp api-token create` (or later in the web UI). Signing in with your company's SSO (OIDC) comes later.

## Context

PLAN §5 calls for hub RBAC with viewer, operator, approver and admin, scoped by fleet group. Until now, `/api` accepted only the development token (`BP_DEV_API_TOKEN`) or nothing. #27's inventory UI and CLI need real logins, and stubbed roles.

## Decision

1. **Roles** (`internal/hub/rbac`): `viewer < operator < approver < admin`.
   - P1 enforces viewer for reads and admin for access and registration management.
   - Operator and approver gate nothing until plans exist (P3/P4); the checks are in place for them.
2. **Fleet scope:** each token lists the fleets it may see (empty means all). Reads are filtered by it (the read API, #27 PR 2).
   - Machine registration isn't fleet-scoped yet, so its routes need an all-fleets admin.
   - A token can only be created by someone whose grant covers it: same or lower role, within their own fleets.
3. **Tokens:**
   - Format: `bpt_<16 hex id>.<43-char secret>`. The prefix is recognisable to people and secret scanners, and matches `bpr_` registration tokens.
   - Postgres stores the ID, name, role, fleets, SHA-256 of the secret, creator, expiry, last use and revocation.
   - Each request looks a token up by ID and compares the hash in constant time.
   - Last use is recorded at most once a minute, so requests don't each cause a write.
4. **Bootstrap:** `bp-hub admin-token create --name … [--role] [--fleet] [--expires-in]` runs on the hub host with the database URL. It applies migrations first, so it works before the first hub start, and prints the token once.
5. **API:**
   - `GET /api/v1/whoami` (viewer).
   - `POST`/`GET /api/v1/api-tokens` and `DELETE /api/v1/api-tokens/{id}` (admin; revoking needs an all-fleets admin).
   - CLI: `bp api-token create|list|revoke` and `bp whoami`.
6. **The development token stays** as an all-fleets admin, so labs and the dev fleet work unchanged. The hub warns at start-up when it's set.
7. **SSO (OIDC) comes later, in its own ADR.** It will map identity-provider groups to the same grants.

## Alternatives considered

- **OIDC from day 1:** needs an identity provider in every lab and demo. Tokens work everywhere now, and OIDC can map onto the same grants later.
- **JWTs signed by the hub:** they can't be revoked without a deny-list, which means a database lookup anyway.
- **Storing token secrets encrypted rather than hashed:** the hub never needs the secret back, so a hash is strictly safer.

## Consequences

- The UI and CLI (#27) log in with these tokens. The web UI exchanges a token for a session cookie (#27 PR 3).
- Every new API route chooses a minimum role and, for fleet data, filters by the caller's fleets.
- Fleet-scoping registration (fleet admins approving their own machines) is a later change. Until then those routes need an all-fleets admin.
