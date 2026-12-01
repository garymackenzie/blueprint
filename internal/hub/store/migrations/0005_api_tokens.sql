-- Operator API tokens and hub RBAC (#27, ADR-0014). Only a hash of each
-- token's secret is stored.
CREATE TABLE api_tokens (
    id           text        PRIMARY KEY CHECK (id ~ '^[0-9a-f]{16}$'),
    name         text        NOT NULL,
    role         text        NOT NULL CHECK (role IN ('viewer', 'operator', 'approver', 'admin')),
    -- Fleets the token may see; empty: every fleet.
    fleets       text[]      NOT NULL DEFAULT '{}',
    secret_hash  bytea       NOT NULL CHECK (length(secret_hash) = 32),
    created_by   text        NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz,
    last_used_at timestamptz,
    revoked_at   timestamptz
);
