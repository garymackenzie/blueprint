package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/garymackenzie/blueprint/internal/hub/drift"
	"github.com/garymackenzie/blueprint/internal/hub/invariants"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// Fleet-wide drift queries (#36, ADR-0027).

// groupScope is the prefix of a desired-state group's scope name in a
// rendered body ("Group asia").
const groupScope = "Group "

// driftFilter returns f's conditions on drift_reports r as SQL to append
// to a WHERE clause, adding their values to args. The SQL is built only
// from constants and placeholders.
//
//   - Layer and State: the target has items in that state (any problem,
//     with a layer but no state) in that layer (any, with no layer).
//   - Groups: the target's current render includes any of the groups.
//     Group membership comes from rendered_targets, not the report's render
//     digest (ADR-0027 §2), so targets with invalid desired state match no
//     group.
//   - Labels: the target's site has all of the labels.
//   - Status and Stale: the report's columns.
func driftFilter(f drift.Filter, args *[]any) (string, error) {
	var b strings.Builder
	arg := func(v any) string {
		*args = append(*args, v)
		return "$" + strconv.Itoa(len(*args))
	}
	if f.Fingerprint != "" {
		return "", drift.ErrFingerprints
	}
	if f.Layer != desired.LayerUnspecified || f.State != "" {
		var columns []string
		switch col, ok := layerColumn[f.State]; {
		case f.State == "":
			columns = []string{"drifted", "missing", "unexpected", "unknown"}
		case ok:
			columns = []string{col}
		default:
			return "", fmt.Errorf("%w: unknown state %q", ErrBadDrift, f.State)
		}
		layer := ""
		if f.Layer != desired.LayerUnspecified {
			layer = "(l->>'layer')::int = " + arg(int32(f.Layer)) + " AND "
		}
		fmt.Fprintf(&b, `
  AND EXISTS (SELECT 1 FROM jsonb_array_elements(r.layers) l, unnest(%s::text[]) c
              WHERE %sCOALESCE((l->>c)::int, 0) > 0)`, arg(columns), layer)
	}
	if len(f.Groups) > 0 {
		scopes := make([]string, len(f.Groups))
		for i, g := range f.Groups {
			scopes[i] = groupScope + g
		}
		fmt.Fprintf(&b, `
  AND EXISTS (SELECT 1 FROM rendered_targets t JOIN rendered_bodies b ON b.digest = t.digest
              WHERE t.fleet_id = r.fleet_id AND t.site_id = r.site_id AND t.cluster_id = r.cluster_id
                AND t.status = 'ok' AND b.scopes && %s::text[])`, arg(scopes))
	}
	if len(f.Labels) > 0 {
		labels, err := json.Marshal(f.Labels)
		if err != nil {
			return "", fmt.Errorf("encoding labels: %w", err)
		}
		fmt.Fprintf(&b, `
  AND EXISTS (SELECT 1 FROM sites s WHERE s.fleet_id = r.fleet_id AND s.id = r.site_id AND s.labels @> %s::jsonb)`, arg(string(labels)))
	}
	switch f.Status {
	case "":
	case drift.StatusOK, drift.StatusDesiredInvalid:
		b.WriteString("\n  AND r.status = " + arg(string(f.Status)))
	default:
		return "", fmt.Errorf("%w: unknown status %q", ErrBadDrift, f.Status)
	}
	if f.Stale != nil {
		b.WriteString("\n  AND r.stale = " + arg(*f.Stale))
	}
	return b.String(), nil
}

// severities, most severe first: a cell's worst severity is the lowest
// position (array_position is 1-based).
var severities = []string{
	string(invariants.SeverityCritical), string(invariants.SeverityHigh),
	string(invariants.SeverityMedium), string(invariants.SeverityLow),
}

// Heatmap counts fleet's drift by row (by: each desired-state group, each
// value of the site label, or the whole fleet) and layer, over the targets
// the filter matches, in one statement. A ByGroup heatmap leaves targets
// with invalid desired state out of its rows; Heatmap.Invalid counts them.
//
// Targets are counted per "bucket" first (a render body for groups, a
// label value, or the fleet), and only then are buckets fanned out to the
// groups they're in, so a target in several groups costs no extra work.
// Only layers with something to count are expanded.
func (d *DriftReports) Heatmap(ctx context.Context, fleet string, f drift.Filter, by drift.HeatmapBy, label string) (drift.Heatmap, error) {
	args := []any{fleet, severities}
	where, err := driftFilter(f, &args)
	if err != nil {
		return drift.Heatmap{}, err
	}
	// bucket: each report's bucket; rows: which reports go in rows; keys:
	// each bucket's row keys.
	var join, bucket, rows, keys string
	switch by {
	case drift.ByGroup:
		join = `
    LEFT JOIN rendered_targets t ON t.fleet_id = r.fleet_id AND t.site_id = r.site_id AND t.cluster_id = r.cluster_id AND t.status = 'ok'`
		bucket, rows = "encode(t.digest, 'hex')", "m.status = 'ok'"
		keys = `SELECT encode(b.digest, 'hex') AS g, substr(sc, 7) AS key
    FROM rendered_bodies b CROSS JOIN LATERAL unnest(b.scopes) sc
    WHERE b.digest IN (SELECT decode(g, 'hex') FROM pg WHERE g IS NOT NULL) AND starts_with(sc, '` + groupScope + `')`
	case drift.ByLabel:
		if label == "" {
			return drift.Heatmap{}, fmt.Errorf("%w: a label heatmap needs a label", ErrBadDrift)
		}
		args = append(args, label)
		join = `
    LEFT JOIN sites s ON s.fleet_id = r.fleet_id AND s.id = r.site_id`
		bucket, rows, keys = "s.labels->>$"+strconv.Itoa(len(args)), "true", "SELECT g, g AS key FROM pg"
	case drift.ByNone:
		bucket, rows, keys = "r.fleet_id::text", "true", "SELECT g, g AS key FROM pg"
	default:
		return drift.Heatmap{}, fmt.Errorf("%w: unknown heatmap rows %q", ErrBadDrift, by)
	}
	res, err := d.Pool.Query(ctx, `
WITH m AS (
    SELECT r.status, r.layers, `+bucket+` AS g
    FROM drift_reports r`+join+`
    WHERE r.fleet_id = $1`+where+`
), pg AS (
    SELECT g, count(*) AS n FROM m WHERE `+rows+` GROUP BY g
), pl AS (
    SELECT m.g, l.layer,
           count(*) FILTER (WHERE x.d > 0) AS dr, count(*) FILTER (WHERE x.d = 0 AND l.unknown > 0) AS uo,
           sum(x.d) AS items, sum(COALESCE(l."invariantsFailed", 0)) AS inv,
           min(array_position($2::text[], l."worstSeverity")) AS sev
    FROM m
    CROSS JOIN LATERAL jsonb_to_recordset(m.layers) AS l(layer int, drifted int, missing int, unexpected int, unknown int,
        "invariantsFailed" int, "worstSeverity" text)
    CROSS JOIN LATERAL (SELECT COALESCE(l.drifted, 0) + COALESCE(l.missing, 0) + COALESCE(l.unexpected, 0) AS d) x
    WHERE `+rows+` AND (x.d > 0 OR l.unknown > 0 OR l."invariantsFailed" > 0)
    GROUP BY m.g, l.layer
), gk AS (
    `+keys+`
)
SELECT NULL::text, -1, count(*), count(*) FILTER (WHERE status = 'desired-invalid'), 0, 0, 0, NULL::int FROM m
UNION ALL
SELECT gk.key, 0, sum(pg.n)::bigint, 0, 0, 0, 0, NULL::int FROM pg LEFT JOIN gk USING (g) GROUP BY gk.key
UNION ALL
SELECT gk.key, pl.layer, 0, sum(pl.dr)::bigint, sum(pl.uo)::bigint, sum(pl.items)::bigint, sum(pl.inv)::bigint, min(pl.sev)
FROM pl LEFT JOIN gk USING (g) GROUP BY gk.key, pl.layer`, args...)
	if err != nil {
		return drift.Heatmap{}, fmt.Errorf("aggregating the drift of %s: %w", fleet, err)
	}
	defer res.Close()
	h := drift.Heatmap{By: by}
	if by == drift.ByLabel {
		h.Label = label
	}
	var tallies []drift.HeatTally
	for res.Next() {
		var (
			key      *string
			layer    int
			t        drift.HeatTally
			worst    *int
			n, items int64
		)
		if err = res.Scan(&key, &layer, &t.Targets, &t.Drifted, &t.UnknownOnly, &items, &n, &worst); err != nil {
			return drift.Heatmap{}, fmt.Errorf("reading the drift of %s: %w", fleet, err)
		}
		if layer < 0 {
			h.Targets, h.Invalid = t.Targets, t.Drifted
			continue
		}
		t.Layer, t.Items, t.InvariantsFailed = desired.Layer(layer), int(items), int(n)
		if worst != nil && *worst >= 1 && *worst <= len(severities) {
			t.WorstSeverity = invariants.Severity(severities[*worst-1])
		}
		switch {
		case key != nil && by == drift.ByNone:
			t.Key = fleet
		case key != nil:
			t.Key = *key
		case by == drift.ByGroup:
			t.Key, t.None = drift.NoGroupKey, true
		default:
			t.Key, t.None = drift.NoLabelKey, true
		}
		tallies = append(tallies, t)
	}
	if err = res.Err(); err != nil {
		return drift.Heatmap{}, fmt.Errorf("aggregating the drift of %s: %w", fleet, err)
	}
	h.Rows, h.TruncatedRows = drift.BuildHeatmap(tallies, drift.MaxHeatmapRows)
	return h, nil
}

// Facets lists the desired-state groups and site labels of the targets
// the filter matches, with their target counts: at most MaxFacetGroups
// groups, and the MaxFacetValues most common values of the MaxFacetKeys
// most common label keys.
func (d *DriftReports) Facets(ctx context.Context, fleet string, f drift.Filter) (drift.Facets, error) {
	out := drift.Facets{Groups: []drift.GroupFacet{}, Labels: []drift.LabelFacet{}}
	args := []any{fleet}
	where, err := driftFilter(f, &args)
	if err != nil {
		return drift.Facets{}, err
	}
	args = append(args, drift.MaxFacetGroups+1)
	rows, err := d.Pool.Query(ctx, `
SELECT substr(sc, 7), count(*), count(*) FILTER (WHERE r.drifted > 0)
FROM drift_reports r
JOIN rendered_targets t ON t.fleet_id = r.fleet_id AND t.site_id = r.site_id AND t.cluster_id = r.cluster_id AND t.status = 'ok'
JOIN rendered_bodies b ON b.digest = t.digest
CROSS JOIN LATERAL unnest(b.scopes) sc
WHERE r.fleet_id = $1 AND starts_with(sc, 'Group ')`+where+`
GROUP BY 1 ORDER BY 2 DESC, 1
LIMIT $`+strconv.Itoa(len(args)), args...)
	if err != nil {
		return drift.Facets{}, fmt.Errorf("listing the drift groups of %s: %w", fleet, err)
	}
	out.Groups, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (drift.GroupFacet, error) {
		var g drift.GroupFacet
		return g, row.Scan(&g.Name, &g.Targets, &g.Drifted)
	})
	if err != nil {
		return drift.Facets{}, fmt.Errorf("listing the drift groups of %s: %w", fleet, err)
	}
	if len(out.Groups) > drift.MaxFacetGroups {
		out.Groups, out.Truncated = out.Groups[:drift.MaxFacetGroups], true
	}
	if out.Labels, err = d.labelFacets(ctx, fleet, args[:len(args)-1], where, &out.Truncated); err != nil {
		return drift.Facets{}, err
	}
	return out, nil
}

// labelFacets lists the most common site label keys and values of the
// reports where selects (args are its values), setting truncated if
// there are more.
func (d *DriftReports) labelFacets(ctx context.Context, fleet string, args []any, where string, truncated *bool) ([]drift.LabelFacet, error) {
	n := len(args)
	args = append(args, drift.MaxFacetKeys+1, drift.MaxFacetValues+1)
	rows, err := d.Pool.Query(ctx, `
WITH kv AS (
    SELECT e.key, e.value, count(*) AS n
    FROM drift_reports r
    JOIN sites s ON s.fleet_id = r.fleet_id AND s.id = r.site_id
    CROSS JOIN LATERAL jsonb_each_text(s.labels) e
    WHERE r.fleet_id = $1`+where+`
    GROUP BY 1, 2
), k AS (
    SELECT key, row_number() OVER (ORDER BY sum(n) DESC, key) AS rk FROM kv GROUP BY key
), v AS (
    SELECT kv.key, kv.value, kv.n, k.rk, row_number() OVER (PARTITION BY kv.key ORDER BY kv.n DESC, kv.value) AS vr
    FROM kv JOIN k USING (key)
)
SELECT key, value, n, rk, vr FROM v WHERE rk <= $`+strconv.Itoa(n+1)+` AND vr <= $`+strconv.Itoa(n+2)+`
ORDER BY rk, vr`, args...)
	if err != nil {
		return nil, fmt.Errorf("listing the drift labels of %s: %w", fleet, err)
	}
	defer rows.Close()
	out := []drift.LabelFacet{}
	for rows.Next() {
		var (
			v      drift.LabelValue
			key    string
			rk, vr int
		)
		if err = rows.Scan(&key, &v.Value, &v.Targets, &rk, &vr); err != nil {
			return nil, fmt.Errorf("reading the drift labels of %s: %w", fleet, err)
		}
		if rk > drift.MaxFacetKeys || vr > drift.MaxFacetValues {
			*truncated = true
			continue
		}
		if len(out) == 0 || out[len(out)-1].Key != key {
			out = append(out, drift.LabelFacet{Key: key})
		}
		out[len(out)-1].Values = append(out[len(out)-1].Values, v)
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("listing the drift labels of %s: %w", fleet, err)
	}
	return out, nil
}

// FleetTotals counts the targets of each fleet with reports, of fleets
// (all of them if empty), ordered by fleet.
func (d *DriftReports) FleetTotals(ctx context.Context, fleets []string) ([]drift.FleetTotals, error) {
	if fleets == nil {
		fleets = []string{}
	}
	rows, err := d.Pool.Query(ctx, `
SELECT fleet_id, count(*), count(*) FILTER (WHERE drifted > 0), count(*) FILTER (WHERE drifted = 0 AND unknown > 0),
       count(*) FILTER (WHERE failed_invariants > 0), count(*) FILTER (WHERE stale),
       count(*) FILTER (WHERE status = 'desired-invalid')
FROM drift_reports
WHERE cardinality($1::text[]) = 0 OR fleet_id = ANY($1::text[])
GROUP BY fleet_id ORDER BY fleet_id`, fleets)
	if err != nil {
		return nil, fmt.Errorf("counting drift by fleet: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (drift.FleetTotals, error) {
		var t drift.FleetTotals
		return t, row.Scan(&t.Fleet, &t.Targets, &t.Drifted, &t.UnknownOnly, &t.FailedInvariants, &t.Stale, &t.Invalid)
	})
	if err != nil {
		return nil, fmt.Errorf("counting drift by fleet: %w", err)
	}
	if out == nil {
		out = []drift.FleetTotals{}
	}
	return out, nil
}

// Freshness returns how many reports fleet has and when the newest
// changed (zero if none): if neither moved, its drift didn't change. It
// reads only the (fleet_id, changed_at) index.
func (d *DriftReports) Freshness(ctx context.Context, fleet string) (int, time.Time, error) {
	var (
		n      int
		newest *time.Time
	)
	err := d.Pool.QueryRow(ctx, `SELECT count(*), max(changed_at) FROM drift_reports WHERE fleet_id = $1`, fleet).Scan(&n, &newest)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, time.Time{}, fmt.Errorf("probing the drift of %s: %w", fleet, err)
	}
	if newest == nil {
		return n, time.Time{}, nil
	}
	return n, *newest, nil
}
