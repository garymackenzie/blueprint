-- Renewal, revocation and retirement (ADR-0008).

-- 'revoked': an admin revoked the agent; its identity is free for a replacement
-- but its hardware stays flagged. 'retired': the agent stayed offline beyond
-- maxOffline; identity and hardware are both free. Neither value is used in
-- this migration's transaction.
ALTER TYPE registration_status ADD VALUE IF NOT EXISTS 'revoked';
ALTER TYPE registration_status ADD VALUE IF NOT EXISTS 'retired';

-- The agent's current public key (PKIX DER): renewal requests must be signed
-- by it, and each renewal replaces it.
ALTER TABLE agents ADD COLUMN public_key bytea;
-- Agents issued before this migration still hold their registration key (keys
-- were never rotated before renewal existed), so copy it across.
UPDATE agents a SET public_key = r.public_key
  FROM registrations r
 WHERE r.id = a.registration_id AND r.key_fingerprint = a.key_fingerprint AND a.public_key IS NULL;

-- Every revocation and retirement, kept after the identity is reused. The
-- gateway accepts a certificate only if its key is the identity's current key
-- in agents and that row isn't revoked; this table is the audit trail.
CREATE TABLE agent_revocations (
    id              bigserial   PRIMARY KEY,
    fleet_id        bp_label    NOT NULL,
    site_id         bp_label    NOT NULL,
    cluster_id      text        NOT NULL,
    node_id         text        NOT NULL,
    key_fingerprint text        NOT NULL,
    cert_serial     text        NOT NULL,
    registration_id uuid,
    kind            text        NOT NULL CHECK (kind IN ('revoked', 'retired')),
    reason          text        NOT NULL,
    revoked_at      timestamptz NOT NULL
);
CREATE INDEX agent_revocations_identity_idx ON agent_revocations (fleet_id, site_id, cluster_id, node_id);
CREATE INDEX agent_revocations_key_idx ON agent_revocations (key_fingerprint);
