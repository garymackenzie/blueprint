-- Fleet drift aggregation and filters (#36, ADR-0027).

-- The chain of scopes that produced each body ("Global", "Group asia",
-- "Site lyon", ...), copied out of the body so the drift heatmap can group
-- and filter targets by desired-state group without reading bodies. Bodies
-- are immutable per digest, so this never goes stale.
ALTER TABLE rendered_bodies ADD COLUMN scopes text[] NOT NULL DEFAULT '{}';

UPDATE rendered_bodies
SET scopes = ARRAY(SELECT jsonb_array_elements_text(convert_from(body, 'UTF8')::jsonb -> 'scopes'))
WHERE jsonb_typeof(convert_from(body, 'UTF8')::jsonb -> 'scopes') = 'array';

-- The heatmap's freshness probe (count and newest change per fleet) reads
-- this index only.
CREATE INDEX drift_reports_fleet_changed_idx ON drift_reports (fleet_id, changed_at DESC);
