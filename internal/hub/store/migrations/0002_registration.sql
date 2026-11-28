-- Machine registration (ADR-0008): one image, many machines.

-- Registration tokens. Only the SHA-256 of the secret is stored.
CREATE TABLE registration_tokens (
    id          text        PRIMARY KEY CHECK (id ~ '^[0-9a-f]{16}$'),
    secret_hash bytea       NOT NULL CHECK (length(secret_hash) = 32),
    fleet_id    bp_label    NOT NULL REFERENCES fleets (id) ON DELETE RESTRICT,
    site_id     bp_label,
    site_group  text,
    max_uses    integer     NOT NULL DEFAULT 0 CHECK (max_uses >= 0),
    uses        integer     NOT NULL DEFAULT 0 CHECK (uses >= 0),
    description text        NOT NULL DEFAULT '',
    expires_at  timestamptz,
    revoked_at  timestamptz,
    created_at  timestamptz NOT NULL DEFAULT now()
);

-- Admin-imported manifest: hardware → identity.
CREATE TABLE inventory (
    id         bigserial   PRIMARY KEY,
    fleet_id   bp_label    NOT NULL,
    site_group text,
    site_id    bp_label    NOT NULL,
    cluster_id bp_label,
    node_id    bp_label    NOT NULL,
    serial     text        CHECK (serial = upper(serial)),
    mac        macaddr,
    created_at timestamptz NOT NULL DEFAULT now(),
    CHECK (serial IS NOT NULL OR mac IS NOT NULL)
);
CREATE INDEX inventory_serial_idx ON inventory (serial) WHERE serial IS NOT NULL;
CREATE INDEX inventory_mac_idx ON inventory (mac) WHERE mac IS NOT NULL;

CREATE TYPE registration_status AS ENUM ('pending', 'approved', 'rejected', 'issued');

-- One row per registering key. The proposed or assigned identity lives in the
-- *_id columns (a suggestion while pending, authoritative once approved).
CREATE TABLE registrations (
    id              uuid                PRIMARY KEY DEFAULT gen_random_uuid(),
    key_fingerprint text                NOT NULL UNIQUE CHECK (key_fingerprint ~ '^[0-9a-f]{64}$'),
    public_key      bytea               NOT NULL,
    mode            text                NOT NULL CHECK (mode IN ('node', 'cluster')),
    token_id        text                NOT NULL REFERENCES registration_tokens (id) ON DELETE RESTRICT,
    serial          text,
    macs            macaddr[]           NOT NULL DEFAULT '{}',
    facts           jsonb               NOT NULL,
    status          registration_status NOT NULL DEFAULT 'pending',
    reason          text                NOT NULL DEFAULT '',
    fleet_id        bp_label            NOT NULL,
    site_id         bp_label,
    cluster_id      bp_label,
    node_id         bp_label,
    decided_by      text,
    created_at      timestamptz         NOT NULL DEFAULT now(),
    updated_at      timestamptz         NOT NULL DEFAULT now(),
    last_seen_at    timestamptz         NOT NULL DEFAULT now()
);
CREATE INDEX registrations_status_idx ON registrations (status, created_at);
CREATE INDEX registrations_serial_idx ON registrations (serial) WHERE serial IS NOT NULL;
CREATE INDEX registrations_macs_idx ON registrations USING gin (macs);
-- Backstop: an identity belongs to at most one approved or issued key.
CREATE UNIQUE INDEX registrations_identity_uniq
    ON registrations (fleet_id, COALESCE(site_id, ''), COALESCE(cluster_id, ''), COALESCE(node_id, ''))
    WHERE status IN ('approved', 'issued');

-- Issued identities. One current key per identity; renewal replaces it (PR 2c).
CREATE TABLE agents (
    fleet_id        bp_label    NOT NULL,
    site_id         bp_label    NOT NULL,
    cluster_id      text        NOT NULL DEFAULT '',
    node_id         text        NOT NULL DEFAULT '',
    mode            text        NOT NULL CHECK (mode IN ('node', 'cluster')),
    key_fingerprint text        NOT NULL UNIQUE CHECK (key_fingerprint ~ '^[0-9a-f]{64}$'),
    registration_id uuid        REFERENCES registrations (id) ON DELETE SET NULL,
    cert_serial     text        NOT NULL,
    cert_not_after  timestamptz NOT NULL,
    revoked_at      timestamptz,
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (fleet_id, site_id, cluster_id, node_id),
    FOREIGN KEY (fleet_id, site_id) REFERENCES sites (fleet_id, id) ON DELETE RESTRICT
);
