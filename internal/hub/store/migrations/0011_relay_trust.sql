-- Site relay trust mode per fleet (ADR-0019): "blind" (the default, also
-- for fleets with no row) or "trusted", where a cluster agent relay vouches
-- for its site's agents. Set by fleet admins; every change is kept.
CREATE TABLE relay_trust (
    fleet      bp_label    PRIMARY KEY,
    trust      text        NOT NULL CHECK (trust IN ('blind', 'trusted')),
    updated_by text        NOT NULL,
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE relay_trust_changes (
    id         bigserial   PRIMARY KEY,
    at         timestamptz NOT NULL DEFAULT now(),
    fleet      text        NOT NULL,
    trust      text        NOT NULL,
    changed_by text        NOT NULL,
    token_id   text
);
