-- Drift reports (#33, ADR-0026): each target's current report, and a
-- history entry whenever its digest changes. No foreign keys to the
-- inventory, as for rendered_targets: rows for targets no longer rendered
-- are removed by the drift sweep.

CREATE TABLE drift_reports (
    fleet_id          bp_label    NOT NULL,
    site_id           bp_label    NOT NULL,
    cluster_id        text        NOT NULL DEFAULT '',
    status            text        NOT NULL CHECK (status IN ('ok', 'desired-invalid')),
    engine            integer     NOT NULL,
    revision          bigint      NOT NULL,
    render_digest     bytea       NOT NULL CHECK (length(render_digest) = 32),
    -- What the report was computed from: unchanged means nothing to do.
    input_digest      bytea       NOT NULL CHECK (length(input_digest) = 32),
    digest            bytea       NOT NULL CHECK (length(digest) = 32),
    -- The report's JSON exactly as encoded, so its SHA-256 is the digest
    -- (jsonb would reorder it).
    body              bytea       NOT NULL,
    layers            jsonb       NOT NULL,
    -- For listing and sorting without reading bodies.
    drifted           integer     NOT NULL, -- drifted + missing + unexpected
    unknown           integer     NOT NULL,
    failed_invariants integer     NOT NULL,
    stale             boolean     NOT NULL,
    computed_at       timestamptz NOT NULL,
    changed_at        timestamptz NOT NULL,
    PRIMARY KEY (fleet_id, site_id, cluster_id)
);

CREATE INDEX drift_reports_fleet_idx ON drift_reports (fleet_id, drifted DESC);

CREATE TABLE drift_history (
    fleet_id    bp_label    NOT NULL,
    site_id     bp_label    NOT NULL,
    cluster_id  text        NOT NULL DEFAULT '',
    recorded_at timestamptz NOT NULL,
    status      text        NOT NULL,
    revision    bigint      NOT NULL,
    digest      bytea       NOT NULL,
    layers      jsonb       NOT NULL,
    body        bytea       NOT NULL
) PARTITION BY RANGE (recorded_at);

-- Monthly partitions are created ahead and dropped after
-- BP_DRIFT_HISTORY_MONTHS (default 3) by the hub's housekeeping.
CREATE TABLE drift_history_default PARTITION OF drift_history DEFAULT;
CREATE INDEX drift_history_target_idx ON drift_history (fleet_id, site_id, cluster_id, recorded_at DESC);
