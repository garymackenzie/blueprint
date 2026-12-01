-- Web UI sessions (#27, ADR-0014): a browser exchanges an API token for an
-- HttpOnly session cookie. Only a hash of the cookie is stored. A session
-- made with an API token dies with it (revoked, expired or deleted); one made
-- with the development token has no token_id.
CREATE TABLE ui_sessions (
    id_hash    bytea       PRIMARY KEY CHECK (length(id_hash) = 32),
    token_id   text        REFERENCES api_tokens (id) ON DELETE CASCADE,
    name       text        NOT NULL,
    role       text        NOT NULL CHECK (role IN ('viewer', 'operator', 'approver', 'admin')),
    fleets     text[]      NOT NULL DEFAULT '{}',
    created_at timestamptz NOT NULL DEFAULT now(),
    expires_at timestamptz NOT NULL
);

CREATE INDEX ui_sessions_expires_idx ON ui_sessions (expires_at);
