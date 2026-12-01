-- Observed state (#26, ADR-0010): what agents report, current and history.
-- agent_id is the canonical "fleet/site/cluster/node" key (empty segments for
-- the parts an agent doesn't have), the same as the routing key. No foreign
-- keys to the inventory tables: identities come from verified certificates,
-- and ingest must not fail because an inventory row is missing.

CREATE TABLE agent_state (
    agent_id            text        PRIMARY KEY,
    fleet_id            bp_label    NOT NULL,
    site_id             bp_label    NOT NULL,
    cluster_id          text,
    node_id             text,
    mode                text        NOT NULL CHECK (mode IN ('node', 'cluster')),
    -- NULL until the first complete snapshot.
    generation          bigint,
    state_hash          bytea       CHECK (state_hash IS NULL OR length(state_hash) = 32),
    snapshot_id         text,
    -- The last few applied snapshot IDs, newest first: a redelivered older
    -- snapshot is recognised and not re-applied.
    applied_snapshots   text[]      NOT NULL DEFAULT '{}',
    last_seen_at        timestamptz,
    last_full_sync_at   timestamptz,
    -- When heartbeats first reported a newer generation than the stored one.
    behind_since        timestamptz,
    resync_requested_at timestamptz,
    resync_reason       text,
    updated_at          timestamptz NOT NULL DEFAULT now()
);

CREATE INDEX agent_state_site_idx ON agent_state (fleet_id, site_id);
CREATE INDEX agent_state_last_seen_idx ON agent_state (last_seen_at);

-- Current state: one row per resource. Hash-partitioned by agent so the table
-- and its indexes stay manageable at 20k agents x thousands of resources.
CREATE TABLE observed_resources (
    agent_id         text        NOT NULL,
    layer            smallint    NOT NULL,
    api_version      text        NOT NULL,
    kind             text        NOT NULL,
    namespace        text        NOT NULL,
    name             text        NOT NULL,
    resource_version text        NOT NULL,
    body             jsonb       NOT NULL,
    generation       bigint      NOT NULL,
    updated_at       timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (agent_id, layer, api_version, kind, namespace, name)
) PARTITION BY HASH (agent_id);

DO $$
BEGIN
    FOR i IN 0..15 LOOP
        EXECUTE format(
            'CREATE TABLE observed_resources_p%s PARTITION OF observed_resources FOR VALUES WITH (MODULUS 16, REMAINDER %s)',
            lpad(i::text, 2, '0'), i);
    END LOOP;
END $$;

-- History: every change, append-only. Range-partitioned by month so retention
-- drops whole partitions; the hub creates partitions ahead of time. The
-- default partition only catches rows if that ever falls behind.
CREATE TABLE observed_history (
    agent_id         text        NOT NULL,
    recorded_at      timestamptz NOT NULL,
    generation       bigint      NOT NULL,
    op               text        NOT NULL CHECK (op IN ('upsert', 'delete')),
    layer            smallint    NOT NULL,
    api_version      text        NOT NULL,
    kind             text        NOT NULL,
    namespace        text        NOT NULL,
    name             text        NOT NULL,
    resource_version text        NOT NULL,
    body             jsonb       -- NULL for a delete
) PARTITION BY RANGE (recorded_at);

CREATE TABLE observed_history_default PARTITION OF observed_history DEFAULT;
CREATE INDEX observed_history_agent_idx ON observed_history (agent_id, recorded_at);

-- Snapshot chunks waiting for the rest of their snapshot. Applied together in
-- one transaction, then deleted; abandoned ones are swept.
CREATE TABLE snapshot_chunks (
    agent_id    text        NOT NULL,
    snapshot_id text        NOT NULL,
    chunk_index integer     NOT NULL,
    chunk_count integer     NOT NULL CHECK (chunk_count > 0 AND chunk_index >= 0 AND chunk_index < chunk_count),
    generation  bigint      NOT NULL,
    state_hash  bytea,
    chunk       bytea       NOT NULL, -- protobuf StateSnapshot
    received_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (agent_id, snapshot_id, chunk_index)
);
