-- Revoking an agent (ADR-0008) marks its registration 'revoked', which frees its
-- identity for a replacement machine (the identity index covers only approved
-- and issued registrations).
ALTER TYPE registration_status ADD VALUE IF NOT EXISTS 'revoked';
