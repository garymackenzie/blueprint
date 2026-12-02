-- Desired-state revisions (#30, ADR-0023). A revision is a fleet's YAML
-- files as written, plus who made it and why; it never changes. A fleet's
-- head points at the revision in force and moves by compare-and-set on
-- the parent. Rows carry their fleet (CLAUDE.md invariant 8).

-- File contents, stored once by SHA-256 (as a Git tree shares blobs).
CREATE TABLE desired_blobs (
    sha256  bytea PRIMARY KEY CHECK (length(sha256) = 32),
    content bytea NOT NULL
);

CREATE TABLE desired_revisions (
    id             bigserial   PRIMARY KEY,
    fleet          bp_label    NOT NULL,
    parent_id      bigint,
    author         text        NOT NULL,
    author_token   text,
    author_service boolean     NOT NULL DEFAULT false,
    message        text        NOT NULL CHECK (length(message) BETWEEN 1 AND 4096),
    created_at     timestamptz NOT NULL DEFAULT now(),
    -- sha256 of the canonical set (equal for comment-only changes), and
    -- of the files' paths and contents.
    digest         text        NOT NULL,
    tree_digest    text        NOT NULL,
    file_count     integer     NOT NULL,
    total_bytes    bigint      NOT NULL,
    source         text        NOT NULL CHECK (source IN ('api', 'git')),
    git_commit     text,
    needed_admin   boolean     NOT NULL DEFAULT false,
    UNIQUE (fleet, id),
    FOREIGN KEY (fleet, parent_id) REFERENCES desired_revisions (fleet, id),
    CHECK (parent_id IS NULL OR parent_id < id)
);

CREATE INDEX desired_revisions_fleet_idx ON desired_revisions (fleet, id DESC);

CREATE TABLE desired_revision_files (
    revision_id bigint  NOT NULL REFERENCES desired_revisions (id),
    path        text    NOT NULL,
    blob        bytea   NOT NULL REFERENCES desired_blobs (sha256),
    size        integer NOT NULL,
    PRIMARY KEY (revision_id, path)
);

CREATE TABLE desired_heads (
    fleet       bp_label    PRIMARY KEY,
    revision_id bigint      NOT NULL,
    updated_at  timestamptz NOT NULL DEFAULT now(),
    FOREIGN KEY (fleet, revision_id) REFERENCES desired_revisions (fleet, id)
);

-- Revisions held for an admin instead of becoming head (Git import of a
-- change that needs an admin; P8 change requests later).
CREATE TABLE desired_pending (
    revision_id bigint      PRIMARY KEY REFERENCES desired_revisions (id),
    fleet       bp_label    NOT NULL,
    reason      text        NOT NULL,
    state       text        NOT NULL DEFAULT 'pending'
                CHECK (state IN ('pending', 'applied', 'rejected', 'superseded')),
    decided_by  text,
    decided_at  timestamptz
);

CREATE INDEX desired_pending_fleet_idx ON desired_pending (fleet, state);

-- The audit trail: every head move and every pending decision.
CREATE TABLE desired_head_changes (
    id            bigserial   PRIMARY KEY,
    at            timestamptz NOT NULL DEFAULT now(),
    fleet         text        NOT NULL,
    action        text        NOT NULL CHECK (action IN ('push', 'revert', 'import', 'hold-pending',
                  'apply-pending', 'reject-pending', 'supersede-pending', 'resolve-git')),
    from_revision bigint,
    to_revision   bigint      NOT NULL,
    needed_admin  boolean     NOT NULL DEFAULT false,
    changed_by    text        NOT NULL,
    token_id      text
);

CREATE INDEX desired_head_changes_fleet_idx ON desired_head_changes (fleet, id DESC);

-- Git sync state per fleet (ADR-0023): the commit and revision last known
-- to match, and why sync stopped, if it did.
CREATE TABLE desired_git_sync (
    fleet         bp_label    PRIMARY KEY,
    last_commit   text,
    last_revision bigint,
    state         text        NOT NULL DEFAULT 'ok'
                  CHECK (state IN ('ok', 'conflict', 'awaiting-admin', 'invalid', 'error')),
    -- the failing commit, its problems, the last error: shown by the API
    detail        jsonb       NOT NULL DEFAULT '{}'::jsonb,
    updated_at    timestamptz NOT NULL DEFAULT now()
);

-- Revisions, their files, blobs and the audit trail are append-only.
CREATE FUNCTION desired_append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% is append-only (ADR-0023)', TG_TABLE_NAME;
END
$$;

CREATE TRIGGER desired_revisions_append_only BEFORE UPDATE OR DELETE ON desired_revisions
    FOR EACH ROW EXECUTE FUNCTION desired_append_only();
CREATE TRIGGER desired_revision_files_append_only BEFORE UPDATE OR DELETE ON desired_revision_files
    FOR EACH ROW EXECUTE FUNCTION desired_append_only();
CREATE TRIGGER desired_blobs_append_only BEFORE UPDATE OR DELETE ON desired_blobs
    FOR EACH ROW EXECUTE FUNCTION desired_append_only();
CREATE TRIGGER desired_head_changes_append_only BEFORE UPDATE OR DELETE ON desired_head_changes
    FOR EACH ROW EXECUTE FUNCTION desired_append_only();
