-- Audit of MCP tool calls the hub made on agents (#21, ADR-0016): who called
-- which tool on which agent, with what arguments, and how it went. Results
-- are never stored, only their size. Rows carry the agent's identity keys
-- (CLAUDE.md invariant 8).
CREATE TABLE tool_calls (
    id           bigserial   PRIMARY KEY,
    at           timestamptz NOT NULL DEFAULT now(),
    fleet        text        NOT NULL,
    site         text        NOT NULL,
    cluster      text        NOT NULL DEFAULT '',
    node         text        NOT NULL DEFAULT '',
    tool         text        NOT NULL,
    -- The arguments as given by the caller (capped), not cluster data.
    arguments    jsonb       NOT NULL DEFAULT '{}',
    caller       text        NOT NULL,
    token_id     text,
    outcome      text        NOT NULL CHECK (outcome IN ('ok', 'tool_error', 'offline', 'timeout', 'error')),
    error        text        NOT NULL DEFAULT '',
    duration_ms  integer     NOT NULL,
    result_bytes integer     NOT NULL DEFAULT 0
);

CREATE INDEX tool_calls_fleet_at_idx ON tool_calls (fleet, at DESC, id DESC);
CREATE INDEX tool_calls_at_idx ON tool_calls (at DESC, id DESC);
