-- Inventory: the identity hierarchy every other table hangs off (PLAN §3.2, protocol Identity).
-- Observed-state tables, partitioned by cluster, arrive with #26.

-- Identity segments are DNS-1123 labels (same rule as internal/protocol.ValidateIdentity).
CREATE DOMAIN bp_label AS text
    CHECK (VALUE ~ '^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$');

CREATE TABLE fleets (
    id         bp_label    PRIMARY KEY,
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE sites (
    fleet_id   bp_label    NOT NULL REFERENCES fleets (id) ON DELETE RESTRICT,
    id         bp_label    NOT NULL,
    labels     jsonb       NOT NULL DEFAULT '{}'::jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (fleet_id, id)
);

CREATE TABLE clusters (
    fleet_id   bp_label    NOT NULL,
    site_id    bp_label    NOT NULL,
    id         bp_label    NOT NULL,
    labels     jsonb       NOT NULL DEFAULT '{}'::jsonb,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (fleet_id, site_id, id),
    FOREIGN KEY (fleet_id, site_id) REFERENCES sites (fleet_id, id) ON DELETE RESTRICT
);

-- A node belongs to a site; cluster_id is NULL until it joins a cluster (day-0 bootstrap).
CREATE TABLE nodes (
    fleet_id     bp_label    NOT NULL,
    site_id      bp_label    NOT NULL,
    id           bp_label    NOT NULL,
    cluster_id   bp_label,
    last_seen_at timestamptz,
    created_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (fleet_id, site_id, id),
    FOREIGN KEY (fleet_id, site_id) REFERENCES sites (fleet_id, id) ON DELETE RESTRICT,
    FOREIGN KEY (fleet_id, site_id, cluster_id) REFERENCES clusters (fleet_id, site_id, id) ON DELETE RESTRICT
);

CREATE INDEX nodes_cluster_idx ON nodes (fleet_id, site_id, cluster_id);
