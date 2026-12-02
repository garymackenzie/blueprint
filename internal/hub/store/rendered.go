package store

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/garymackenzie/blueprint/internal/hub/render"
)

// ErrBadRender means results passed to Rendered.Put don't fit together:
// another fleet, a target twice, or a malformed digest.
var ErrBadRender = errors.New("bad render results")

// Rendered stores rendered desired state (#31, ADR-0024): bodies once per
// digest, and each target's current render. It implements render.Store.
type Rendered struct {
	Pool *pgxpool.Pool
}

var _ render.Store = (*Rendered)(nil)

// Put stores results rendered from revision, all of fleet, in one
// transaction. With complete, the fleet's other targets are deleted. It
// returns the results whose status or digest changed, new ones included.
func (s *Rendered) Put(ctx context.Context, fleet string, revision int64, results []render.Result, complete bool) ([]render.Result, error) {
	var (
		sites, clusters, statuses []string
		digests, bodyDigests      [][]byte
		bodies                    [][]byte
		problems                  []*string
	)
	seen := map[render.TargetID]bool{}
	byID := map[[2]string]render.Result{}
	for _, r := range results {
		d, err := hex.DecodeString(r.Digest)
		switch {
		case r.ID.Fleet != fleet:
			return nil, fmt.Errorf("%w: %v is not of fleet %s", ErrBadRender, r.ID, fleet)
		case seen[r.ID]:
			return nil, fmt.Errorf("%w: %v twice", ErrBadRender, r.ID)
		case err != nil || len(d) != 32:
			return nil, fmt.Errorf("%w: %v has digest %q", ErrBadRender, r.ID, r.Digest)
		}
		seen[r.ID] = true
		byID[[2]string{r.ID.Site, r.ID.Cluster}] = r
		sites, clusters, statuses, digests = append(sites, r.ID.Site), append(clusters, r.ID.Cluster), append(statuses, string(r.Status)), append(digests, d)
		var p *string
		if r.Status == render.StatusInvalid {
			raw, err := json.Marshal(r.Problems)
			if err != nil {
				return nil, fmt.Errorf("encoding problems: %w", err)
			}
			text := string(raw)
			p = &text
		} else {
			bodyDigests, bodies = append(bodyDigests, d), append(bodies, r.Body)
		}
		problems = append(problems, p)
	}

	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("beginning: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // a no-op after Commit
	if _, err = tx.Exec(ctx, `
INSERT INTO rendered_bodies (digest, body)
SELECT * FROM unnest($1::bytea[], $2::bytea[])
ON CONFLICT (digest) DO NOTHING`, bodyDigests, bodies); err != nil {
		return nil, fmt.Errorf("storing rendered bodies: %w", err)
	}
	rows, err := tx.Query(ctx, `
INSERT INTO rendered_targets AS t (fleet_id, site_id, cluster_id, revision, status, digest, problems, invalid_since)
SELECT $1, u.site, u.cluster, $2, u.status, u.digest, u.problems::jsonb,
       CASE WHEN u.status = 'invalid' THEN now() END
FROM unnest($3::text[], $4::text[], $5::text[], $6::bytea[], $7::text[]) AS u(site, cluster, status, digest, problems)
ON CONFLICT (fleet_id, site_id, cluster_id) DO UPDATE SET
    revision      = EXCLUDED.revision,
    status        = EXCLUDED.status,
    digest        = EXCLUDED.digest,
    problems      = EXCLUDED.problems,
    rendered_at   = now(),
    changed_at    = CASE WHEN t.status = EXCLUDED.status AND t.digest = EXCLUDED.digest THEN t.changed_at ELSE now() END,
    invalid_since = CASE WHEN EXCLUDED.status = 'invalid' THEN COALESCE(t.invalid_since, now()) END
RETURNING site_id, cluster_id, changed_at = rendered_at`,
		fleet, revision, sites, clusters, statuses, digests, problems)
	if err != nil {
		return nil, fmt.Errorf("storing rendered targets: %w", err)
	}
	var changed []render.Result
	for rows.Next() {
		var site, cluster string
		var isChanged bool
		if err = rows.Scan(&site, &cluster, &isChanged); err != nil {
			rows.Close()
			return nil, fmt.Errorf("reading stored targets: %w", err)
		}
		if isChanged {
			changed = append(changed, byID[[2]string{site, cluster}])
		}
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("storing rendered targets: %w", err)
	}
	if complete {
		if _, err = tx.Exec(ctx, `
DELETE FROM rendered_targets t
WHERE t.fleet_id = $1
  AND NOT EXISTS (SELECT 1 FROM unnest($2::text[], $3::text[]) AS u(site, cluster)
                  WHERE u.site = t.site_id AND u.cluster = t.cluster_id)`, fleet, sites, clusters); err != nil {
			return nil, fmt.Errorf("deleting old rendered targets: %w", err)
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("committing renders: %w", err)
	}
	return changed, nil
}

// Get returns a target's stored render with its body, or render.ErrNotFound.
func (s *Rendered) Get(ctx context.Context, id render.TargetID) (render.Stored, error) {
	var (
		st           render.Stored
		status       string
		digest       []byte
		problems     []byte
		invalidSince *time.Time
	)
	err := s.Pool.QueryRow(ctx, `
SELECT t.revision, t.status, t.digest, t.problems, t.rendered_at, t.changed_at, t.invalid_since, b.body
FROM rendered_targets t
LEFT JOIN rendered_bodies b ON t.status = 'ok' AND b.digest = t.digest
WHERE t.fleet_id = $1 AND t.site_id = $2 AND t.cluster_id = $3`, id.Fleet, id.Site, id.Cluster).Scan(
		&st.Revision, &status, &digest, &problems, &st.RenderedAt, &st.ChangedAt, &invalidSince, &st.Body)
	if errors.Is(err, pgx.ErrNoRows) {
		return render.Stored{}, render.ErrNotFound
	}
	if err != nil {
		return render.Stored{}, fmt.Errorf("reading the render of %v: %w", id, err)
	}
	st.ID, st.Status, st.Digest = id, render.Status(status), hex.EncodeToString(digest)
	if problems != nil {
		if err = json.Unmarshal(problems, &st.Problems); err != nil {
			return render.Stored{}, fmt.Errorf("decoding the problems of %v: %w", id, err)
		}
	}
	if invalidSince != nil {
		st.InvalidSince = *invalidSince
	}
	return st, nil
}

// Digests returns the status and digest of every stored target of fleet.
func (s *Rendered) Digests(ctx context.Context, fleet string) (map[render.TargetID]render.Result, error) {
	rows, err := s.Pool.Query(ctx, `SELECT site_id, cluster_id, status, digest FROM rendered_targets WHERE fleet_id = $1`, fleet)
	if err != nil {
		return nil, fmt.Errorf("listing renders of %s: %w", fleet, err)
	}
	defer rows.Close()
	out := map[render.TargetID]render.Result{}
	for rows.Next() {
		var site, cluster, status string
		var digest []byte
		if err = rows.Scan(&site, &cluster, &status, &digest); err != nil {
			return nil, fmt.Errorf("reading renders of %s: %w", fleet, err)
		}
		id := render.TargetID{Fleet: fleet, Site: site, Cluster: cluster}
		out[id] = render.Result{ID: id, Status: render.Status(status), Digest: hex.EncodeToString(digest)}
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("listing renders of %s: %w", fleet, err)
	}
	return out, nil
}

// PruneBodies deletes bodies created before cutoff that no target uses,
// and returns how many it deleted.
func (s *Rendered) PruneBodies(ctx context.Context, cutoff time.Time) (int64, error) {
	tag, err := s.Pool.Exec(ctx, `
DELETE FROM rendered_bodies b
WHERE b.created_at < $1
  AND NOT EXISTS (SELECT 1 FROM rendered_targets t WHERE t.digest = b.digest)`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("pruning rendered bodies: %w", err)
	}
	return tag.RowsAffected(), nil
}
