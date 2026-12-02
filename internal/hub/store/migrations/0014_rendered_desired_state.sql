-- Rendered desired state (#31, ADR-0024): each target's checklist, stored
-- once per digest, and every target's current render. Targets with the same
-- chain of documents share a body.

CREATE TABLE rendered_bodies (
    digest     bytea       PRIMARY KEY CHECK (length(digest) = 32),
    -- The canonical JSON exactly as rendered, so its SHA-256 is the digest
    -- (jsonb would reorder it).
    body       bytea       NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

-- One row per target: a cluster, or a site's nodes with no cluster
-- (cluster_id ''). No foreign keys to the inventory: a target exists because
-- the inventory listed it when rendering, and rows go when it no longer does.
CREATE TABLE rendered_targets (
    fleet_id      bp_label    NOT NULL,
    site_id       bp_label    NOT NULL,
    cluster_id    text        NOT NULL DEFAULT '',
    revision      bigint      NOT NULL,
    status        text        NOT NULL CHECK (status IN ('ok', 'invalid')),
    -- For an ok target, the body's digest (a rendered_bodies row); for an
    -- invalid one, the digest of its problems.
    digest        bytea       NOT NULL CHECK (length(digest) = 32),
    problems      jsonb,
    rendered_at   timestamptz NOT NULL DEFAULT now(),
    changed_at    timestamptz NOT NULL DEFAULT now(),
    invalid_since timestamptz,
    PRIMARY KEY (fleet_id, site_id, cluster_id),
    CHECK ((status = 'invalid') = (invalid_since IS NOT NULL))
);

CREATE INDEX rendered_targets_digest_idx ON rendered_targets (digest);
