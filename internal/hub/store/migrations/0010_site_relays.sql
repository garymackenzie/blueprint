-- Site relays (ADR-0019): how each agent last reached the hub (directly,
-- relayed end to end, or vouched for by a trusted relay) and through which
-- relay, and each site's current relay assignment, for the UI and API.
ALTER TABLE agent_state ADD COLUMN path text NOT NULL DEFAULT ''
  CHECK (path IN ('', 'direct', 'relayed', 'vouched'));
ALTER TABLE agent_state ADD COLUMN via_agent_id text;

CREATE TABLE site_relays (
  fleet_id       text NOT NULL,
  site_id        text NOT NULL,
  relay_agent_id text,                 -- NULL: no relay, agents connect directly
  relay_mode     text NOT NULL DEFAULT '',
  trust          text NOT NULL DEFAULT 'blind' CHECK (trust IN ('blind', 'trusted')),
  epoch          bigint NOT NULL,
  since          timestamptz NOT NULL,
  lost_at        timestamptz,          -- the relay is gone, in its grace period
  updated_at     timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (fleet_id, site_id)
);
