-- Tool policies (#21, ADR-0016): which MCP tools agents expose, set by
-- admins on the hub for a fleet, a site or one agent; the most specific
-- wins. An empty site, cluster and node mean "the whole fleet"; an empty
-- cluster and node, "the whole site".
CREATE TABLE tool_policies (
    fleet            bp_label    NOT NULL,
    site             text        NOT NULL DEFAULT '',
    cluster          text        NOT NULL DEFAULT '',
    node             text        NOT NULL DEFAULT '',
    disabled_tools   text[]      NOT NULL DEFAULT '{}',
    allow_read_write boolean     NOT NULL DEFAULT false,
    updated_by       text        NOT NULL,
    updated_at       timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (fleet, site, cluster, node),
    CHECK (site <> '' OR (cluster = '' AND node = ''))
);

-- Every change, in order. Its version is a hub-wide counter: the policy in
-- effect for an agent never goes back to a lower version, even when an
-- override is removed (agents ignore older versions).
CREATE TABLE tool_policy_changes (
    version          bigserial   PRIMARY KEY,
    at               timestamptz NOT NULL DEFAULT now(),
    fleet            text        NOT NULL,
    site             text        NOT NULL,
    cluster          text        NOT NULL,
    node             text        NOT NULL,
    action           text        NOT NULL CHECK (action IN ('set', 'clear')),
    disabled_tools   text[]      NOT NULL DEFAULT '{}',
    allow_read_write boolean     NOT NULL DEFAULT false,
    changed_by       text        NOT NULL
);

-- What an agent said it can do when it last connected (Hello capabilities):
-- "mcp", and "mcp.write-locked" when the site keeps read-write tools off.
ALTER TABLE agent_state ADD COLUMN capabilities text[] NOT NULL DEFAULT '{}';
