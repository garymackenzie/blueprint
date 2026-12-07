package store

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/garymackenzie/blueprint/internal/hub/drift"
	"github.com/garymackenzie/blueprint/internal/hub/render"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// ErrBadDrift means a report passed to DriftReports.Put can't be stored:
// no report, or a malformed digest.
var ErrBadDrift = errors.New("bad drift report")

// DriftReports keeps each target's current drift report and its history
// (#33, ADR-0026).
type DriftReports struct {
	Pool *pgxpool.Pool
}

// Put stores s as its target's current report. If the report's digest is
// the stored one, only computed_at and the input digest are refreshed;
// otherwise the report replaces it, changed_at is s.ComputedAt and a
// history entry is written (Q4). It reports whether the digest changed.
func (d *DriftReports) Put(ctx context.Context, s drift.Stored) (bool, error) {
	if s.Report == nil {
		return false, fmt.Errorf("%w: no report", ErrBadDrift)
	}
	id := s.Report.Target
	body, digestHex, err := s.Report.Encode()
	if err != nil {
		return false, err
	}
	digest, _ := hex.DecodeString(digestHex)
	input, errI := hex.DecodeString(s.InputDigest)
	rendered, errR := hex.DecodeString(s.Report.Render)
	if errI != nil || len(input) != 32 || errR != nil || len(rendered) != 32 {
		return false, fmt.Errorf("%w: %v has input digest %q, render digest %q", ErrBadDrift, id, s.InputDigest, s.Report.Render)
	}
	layers, err := json.Marshal(s.Report.Layers)
	if err != nil {
		return false, fmt.Errorf("encoding the layers of %v: %w", id, err)
	}
	drifted, unknown, failed := s.Report.Counts()

	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("beginning: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // a no-op after Commit
	var (
		oldDigest []byte
		oldStatus string
	)
	err = tx.QueryRow(ctx, `SELECT digest, status FROM drift_reports
		WHERE fleet_id = $1 AND site_id = $2 AND cluster_id = $3 FOR UPDATE`, id.Fleet, id.Site, id.Cluster).Scan(&oldDigest, &oldStatus)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, fmt.Errorf("reading the drift report of %v: %w", id, err)
	}
	changed := errors.Is(err, pgx.ErrNoRows) || !bytes.Equal(oldDigest, digest) || oldStatus != string(s.Status)
	_, err = tx.Exec(ctx, `
INSERT INTO drift_reports AS r (fleet_id, site_id, cluster_id, status, engine, revision, render_digest, input_digest,
    digest, body, layers, drifted, unknown, failed_invariants, stale, computed_at, changed_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11::jsonb, $12, $13, $14, $15, $16, $16)
ON CONFLICT (fleet_id, site_id, cluster_id) DO UPDATE SET
    status = EXCLUDED.status, engine = EXCLUDED.engine, revision = EXCLUDED.revision,
    render_digest = EXCLUDED.render_digest, input_digest = EXCLUDED.input_digest,
    digest = EXCLUDED.digest, body = EXCLUDED.body, layers = EXCLUDED.layers,
    drifted = EXCLUDED.drifted, unknown = EXCLUDED.unknown, failed_invariants = EXCLUDED.failed_invariants,
    stale = EXCLUDED.stale, computed_at = EXCLUDED.computed_at,
    changed_at = CASE WHEN $17 THEN EXCLUDED.computed_at ELSE r.changed_at END`,
		id.Fleet, id.Site, id.Cluster, string(s.Status), s.Report.Engine, s.Report.Revision, rendered, input,
		digest, []byte(body), string(layers), drifted, unknown, failed, s.Report.Stale, s.ComputedAt.UTC(), changed)
	if err != nil {
		return false, fmt.Errorf("storing the drift report of %v: %w", id, err)
	}
	if changed {
		if _, err = tx.Exec(ctx, `
INSERT INTO drift_history (fleet_id, site_id, cluster_id, recorded_at, status, revision, digest, layers, body)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb, $9)`,
			id.Fleet, id.Site, id.Cluster, s.ComputedAt.UTC(), string(s.Status), s.Report.Revision, digest, string(layers), []byte(body)); err != nil {
			return false, fmt.Errorf("recording the drift history of %v: %w", id, err)
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("committing the drift report of %v: %w", id, err)
	}
	return changed, nil
}

// Touch records that id was checked at with an unchanged input: its
// report stands.
func (d *DriftReports) Touch(ctx context.Context, id render.TargetID, at time.Time) error {
	if _, err := d.Pool.Exec(ctx, `UPDATE drift_reports SET computed_at = $4
		WHERE fleet_id = $1 AND site_id = $2 AND cluster_id = $3`, id.Fleet, id.Site, id.Cluster, at.UTC()); err != nil {
		return fmt.Errorf("touching the drift report of %v: %w", id, err)
	}
	return nil
}

// ErrBadCursor means a list cursor wasn't one List returned.
var ErrBadCursor = errors.New("bad cursor")

// layerColumn is each state's count in a layers JSON object.
var layerColumn = map[drift.State]string{
	drift.InSync: "inSync", drift.Drifted: "drifted", drift.Missing: "missing",
	drift.Unexpected: "unexpected", drift.Unknown: "unknown",
}

// List returns fleet's current reports, most drift first (then by site
// and cluster), at most limit, after the cursor a previous page returned
// (empty: the first page). The returned cursor is empty on the last page.
// With a filter, only targets with items in that state (any problem, with
// a layer but no state) in that layer (any, with no layer) are listed.
func (d *DriftReports) List(ctx context.Context, fleet string, f drift.Filter, after string, limit int) ([]drift.Summary, string, error) {
	var (
		afterDrifted          *int
		afterSite, afterClust string
	)
	if after != "" {
		raw, err := base64.RawURLEncoding.DecodeString(after)
		parts := strings.Split(string(raw), "\x00")
		n, convErr := 0, error(nil)
		if err == nil && len(parts) == 3 {
			n, convErr = strconv.Atoi(parts[0])
		}
		if err != nil || len(parts) != 3 || convErr != nil {
			return nil, "", ErrBadCursor
		}
		afterDrifted, afterSite, afterClust = &n, parts[1], parts[2]
	}
	var layer *int32
	if f.Layer != desired.LayerUnspecified {
		l := int32(f.Layer)
		layer = &l
	}
	columns := []string{}
	if f.State != "" {
		col, ok := layerColumn[f.State]
		if !ok {
			return nil, "", fmt.Errorf("%w: unknown state %q", ErrBadDrift, f.State)
		}
		columns = []string{col}
	} else if layer != nil {
		columns = []string{"drifted", "missing", "unexpected", "unknown"}
	}
	rows, err := d.Pool.Query(ctx, `
SELECT site_id, cluster_id, status, digest, layers, drifted, unknown, failed_invariants, stale, computed_at, changed_at
FROM drift_reports r
WHERE fleet_id = $1
  AND ($2::int IS NULL OR drifted < $2 OR (drifted = $2 AND (site_id, cluster_id) > ($3::text, $4::text)))
  AND (cardinality($6::text[]) = 0 OR EXISTS (
        SELECT 1 FROM jsonb_array_elements(r.layers) l, unnest($6::text[]) c
        WHERE ($5::int IS NULL OR (l->>'layer')::int = $5) AND COALESCE((l->>c)::int, 0) > 0))
ORDER BY drifted DESC, site_id, cluster_id
LIMIT $7`, fleet, afterDrifted, afterSite, afterClust, layer, columns, limit+1)
	if err != nil {
		return nil, "", fmt.Errorf("listing drift reports of %s: %w", fleet, err)
	}
	defer rows.Close()
	out := []drift.Summary{}
	for rows.Next() {
		var (
			s              drift.Summary
			status         string
			digest, layers []byte
		)
		s.Target.Fleet = fleet
		if err = rows.Scan(&s.Target.Site, &s.Target.Cluster, &status, &digest, &layers, &s.Drifted, &s.Unknown,
			&s.FailedInvariants, &s.Stale, &s.ComputedAt, &s.ChangedAt); err != nil {
			return nil, "", fmt.Errorf("reading drift reports of %s: %w", fleet, err)
		}
		if err = json.Unmarshal(layers, &s.Layers); err != nil {
			return nil, "", fmt.Errorf("decoding drift reports of %s: %w", fleet, err)
		}
		s.Status, s.Digest = drift.ReportStatus(status), hex.EncodeToString(digest)
		out = append(out, s)
	}
	if err = rows.Err(); err != nil {
		return nil, "", fmt.Errorf("reading drift reports of %s: %w", fleet, err)
	}
	if len(out) <= limit {
		return out, "", nil
	}
	out = out[:limit]
	last := out[limit-1]
	next := base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(last.Drifted) + "\x00" + last.Target.Site + "\x00" + last.Target.Cluster))
	return out, next, nil
}

// Previous is what is kept of id's last run; Found is false if none.
func (d *DriftReports) Previous(ctx context.Context, id render.TargetID) (drift.Previous, error) {
	var (
		p             drift.Previous
		status        string
		input, digest []byte
	)
	err := d.Pool.QueryRow(ctx, `SELECT status, engine, input_digest, digest, computed_at FROM drift_reports
		WHERE fleet_id = $1 AND site_id = $2 AND cluster_id = $3`, id.Fleet, id.Site, id.Cluster).Scan(
		&status, &p.Engine, &input, &digest, &p.ComputedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return drift.Previous{}, nil
	}
	if err != nil {
		return drift.Previous{}, fmt.Errorf("reading the last drift run of %v: %w", id, err)
	}
	p.Found, p.Status, p.InputDigest, p.Digest = true, drift.ReportStatus(status), hex.EncodeToString(input), hex.EncodeToString(digest)
	return p, nil
}

// Get returns id's current report, or render.ErrNotFound.
func (d *DriftReports) Get(ctx context.Context, id render.TargetID) (drift.Stored, error) {
	var (
		s             drift.Stored
		status        string
		input, digest []byte
		body          []byte
	)
	err := d.Pool.QueryRow(ctx, `SELECT status, input_digest, digest, body, computed_at, changed_at FROM drift_reports
		WHERE fleet_id = $1 AND site_id = $2 AND cluster_id = $3`, id.Fleet, id.Site, id.Cluster).Scan(
		&status, &input, &digest, &body, &s.ComputedAt, &s.ChangedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return drift.Stored{}, render.ErrNotFound
	}
	if err != nil {
		return drift.Stored{}, fmt.Errorf("reading the drift report of %v: %w", id, err)
	}
	s.Status, s.InputDigest, s.Digest = drift.ReportStatus(status), hex.EncodeToString(input), hex.EncodeToString(digest)
	if err = json.Unmarshal(body, &s.Report); err != nil {
		return drift.Stored{}, fmt.Errorf("decoding the drift report of %v: %w", id, err)
	}
	return s, nil
}

// History lists id's past reports recorded before before (zero: now),
// newest first, at most limit.
func (d *DriftReports) History(ctx context.Context, id render.TargetID, before time.Time, limit int) ([]drift.HistoryEntry, error) {
	if before.IsZero() {
		before = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	rows, err := d.Pool.Query(ctx, `SELECT recorded_at, status, revision, digest, layers FROM drift_history
		WHERE fleet_id = $1 AND site_id = $2 AND cluster_id = $3 AND recorded_at < $4
		ORDER BY recorded_at DESC LIMIT $5`, id.Fleet, id.Site, id.Cluster, before.UTC(), limit)
	if err != nil {
		return nil, fmt.Errorf("reading the drift history of %v: %w", id, err)
	}
	defer rows.Close()
	out := []drift.HistoryEntry{}
	for rows.Next() {
		var (
			e              drift.HistoryEntry
			status         string
			digest, layers []byte
		)
		if err = rows.Scan(&e.RecordedAt, &status, &e.Revision, &digest, &layers); err != nil {
			return nil, fmt.Errorf("reading the drift history of %v: %w", id, err)
		}
		if err = json.Unmarshal(layers, &e.Layers); err != nil {
			return nil, fmt.Errorf("decoding the drift history of %v: %w", id, err)
		}
		e.Status, e.Digest = drift.ReportStatus(status), hex.EncodeToString(digest)
		out = append(out, e)
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("reading the drift history of %v: %w", id, err)
	}
	return out, nil
}

// HistoryReport returns the most recent past report of id with digest, or
// render.ErrNotFound.
func (d *DriftReports) HistoryReport(ctx context.Context, id render.TargetID, digest string) (drift.Stored, error) {
	raw, err := hex.DecodeString(digest)
	if err != nil || len(raw) != 32 {
		return drift.Stored{}, render.ErrNotFound
	}
	var (
		s      drift.Stored
		status string
		body   []byte
	)
	err = d.Pool.QueryRow(ctx, `SELECT status, body, recorded_at FROM drift_history
		WHERE fleet_id = $1 AND site_id = $2 AND cluster_id = $3 AND digest = $4
		ORDER BY recorded_at DESC LIMIT 1`, id.Fleet, id.Site, id.Cluster, raw).Scan(&status, &body, &s.ChangedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return drift.Stored{}, render.ErrNotFound
	}
	if err != nil {
		return drift.Stored{}, fmt.Errorf("reading a past drift report of %v: %w", id, err)
	}
	s.Status, s.Digest, s.ComputedAt = drift.ReportStatus(status), digest, s.ChangedAt
	if err = json.Unmarshal(body, &s.Report); err != nil {
		return drift.Stored{}, fmt.Errorf("decoding a past drift report of %v: %w", id, err)
	}
	return s, nil
}

// DeleteGone deletes the current reports of targets that are no longer
// rendered, and returns how many. Their history stays until retention
// drops it.
func (d *DriftReports) DeleteGone(ctx context.Context) (int64, error) {
	tag, err := d.Pool.Exec(ctx, `
DELETE FROM drift_reports r
WHERE NOT EXISTS (SELECT 1 FROM rendered_targets t
                  WHERE t.fleet_id = r.fleet_id AND t.site_id = r.site_id AND t.cluster_id = r.cluster_id)`)
	if err != nil {
		return 0, fmt.Errorf("deleting drift reports of old targets: %w", err)
	}
	return tag.RowsAffected(), nil
}

// Due lists the rendered targets the drift sweep should check: no report,
// one from another engine version or of another render, or none computed
// since checkedBefore (ADR-0026: this catches lost events and agents going
// stale, which no event announces).
func (d *DriftReports) Due(ctx context.Context, engine int, checkedBefore time.Time) ([]render.TargetID, error) {
	rows, err := d.Pool.Query(ctx, `
SELECT t.fleet_id, t.site_id, t.cluster_id FROM rendered_targets t
LEFT JOIN drift_reports r ON r.fleet_id = t.fleet_id AND r.site_id = t.site_id AND r.cluster_id = t.cluster_id
WHERE r.fleet_id IS NULL OR r.engine <> $1 OR r.render_digest <> t.digest OR r.computed_at < $2
ORDER BY t.fleet_id, t.site_id, t.cluster_id`, engine, checkedBefore.UTC())
	if err != nil {
		return nil, fmt.Errorf("listing targets due a drift check: %w", err)
	}
	ids, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (render.TargetID, error) {
		var id render.TargetID
		return id, row.Scan(&id.Fleet, &id.Site, &id.Cluster)
	})
	if err != nil {
		return nil, fmt.Errorf("listing targets due a drift check: %w", err)
	}
	return ids, nil
}

// LockSweep takes the drift sweep's lock if no other replica holds it. It
// is held on its own connection until unlock is called (or the connection
// dies).
func (d *DriftReports) LockSweep(ctx context.Context) (unlock func(), ok bool, err error) {
	conn, err := d.Pool.Acquire(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("taking the drift sweep lock: %w", err)
	}
	const key = "bp:drift-sweep"
	if err = conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended($1, 0))`, key).Scan(&ok); err != nil || !ok {
		conn.Release()
		if err != nil {
			return nil, false, fmt.Errorf("taking the drift sweep lock: %w", err)
		}
		return nil, false, nil
	}
	return func() {
		uctx := context.WithoutCancel(ctx)
		var released bool
		if err := conn.QueryRow(uctx, `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, key).Scan(&released); err != nil || !released {
			// The session may still hold the lock. Close the connection so
			// Postgres frees it, rather than returning it to the pool where it
			// would block every replica's sweep until it is recycled.
			_ = conn.Conn().Close(uctx)
		}
		conn.Release()
	}, true, nil
}

// EnsureHistoryPartitions creates the monthly drift history partitions
// from now's month through monthsAhead more (see Observed's).
func (d *DriftReports) EnsureHistoryPartitions(ctx context.Context, now time.Time, monthsAhead int) error {
	return driftHistory.ensure(ctx, d.Pool, now, monthsAhead)
}

// DropHistoryBefore drops monthly drift history partitions that end on or
// before cutoff (BP_DRIFT_HISTORY_MONTHS) and returns their names.
func (d *DriftReports) DropHistoryBefore(ctx context.Context, cutoff time.Time) ([]string, error) {
	return driftHistory.dropBefore(ctx, d.Pool, cutoff)
}
