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
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// ErrBadRender means results passed to Rendered.Put don't fit together:
// another fleet, a target twice, a malformed digest, or a body that isn't
// JSON.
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
		digests                   [][]byte
		problems                  []*string
		bodies                    = bodyBatch{seen: map[string]bool{}}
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
			raw, merr := json.Marshal(r.Problems)
			if merr != nil {
				return nil, fmt.Errorf("encoding problems: %w", merr)
			}
			text := string(raw)
			p = &text
		} else if err = bodies.add(r, d); err != nil {
			return nil, err
		}
		problems = append(problems, p)
	}

	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("beginning: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // a no-op after Commit
	if _, err = tx.Exec(ctx, `
INSERT INTO rendered_bodies (digest, body, scopes)
SELECT u.digest, u.body, ARRAY(SELECT jsonb_array_elements_text(u.scopes::jsonb))
FROM unnest($1::bytea[], $2::bytea[], $3::text[]) AS u(digest, body, scopes)
ON CONFLICT (digest) DO NOTHING`, bodies.digests, bodies.bodies, bodies.scopes); err != nil {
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

// bodyBatch collects the distinct bodies of a Put: targets with the same
// chain share one, so each is sent, and its scopes decoded, once.
type bodyBatch struct {
	seen            map[string]bool
	digests, bodies [][]byte
	scopes          []string // JSON arrays
}

func (b *bodyBatch) add(r render.Result, digest []byte) error {
	if b.seen[r.Digest] {
		return nil
	}
	b.seen[r.Digest] = true
	var head struct {
		Scopes []string `json:"scopes"`
	}
	if err := json.Unmarshal(r.Body, &head); err != nil {
		return fmt.Errorf("%w: %v has a body that isn't JSON: %w", ErrBadRender, r.ID, err)
	}
	if head.Scopes == nil {
		head.Scopes = []string{}
	}
	sc, err := json.Marshal(head.Scopes)
	if err != nil {
		return fmt.Errorf("encoding the scopes of %v: %w", r.ID, err)
	}
	b.digests, b.bodies, b.scopes = append(b.digests, digest), append(b.bodies, r.Body), append(b.scopes, string(sc))
	return nil
}

// Get returns a target's stored render with its body, or render.ErrNotFound.
func (s *Rendered) Get(ctx context.Context, id render.TargetID) (render.Stored, error) {
	return getRender(ctx, s.Pool, id, true)
}

// rowQuerier is a pool or a transaction.
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// getRender reads a target's stored render, with its body if withBody,
// or render.ErrNotFound.
func getRender(ctx context.Context, q rowQuerier, id render.TargetID, withBody bool) (render.Stored, error) {
	var (
		st           render.Stored
		status       string
		digest       []byte
		problems     []byte
		invalidSince *time.Time
	)
	err := q.QueryRow(ctx, `
SELECT t.revision, t.status, t.digest, t.problems, t.rendered_at, t.changed_at, t.invalid_since, b.body
FROM rendered_targets t
LEFT JOIN rendered_bodies b ON $4 AND t.status = 'ok' AND b.digest = t.digest
WHERE t.fleet_id = $1 AND t.site_id = $2 AND t.cluster_id = $3`, id.Fleet, id.Site, id.Cluster, withBody).Scan(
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

// RenderTargets lists what to render from the inventory (render.Targets):
// every cluster, and every site with nodes that haven't joined one, each
// with its site's labels. Agents that report state without a registration
// row count too, as the inventory pages do.
type RenderTargets struct {
	Pool *pgxpool.Pool
}

var _ render.Targets = (*RenderTargets)(nil)

const renderTargetsSQL = `
WITH t AS (
    SELECT site_id::text AS site, id::text AS cluster FROM clusters WHERE fleet_id = $1
    UNION SELECT site_id::text, '' FROM nodes WHERE fleet_id = $1 AND cluster_id IS NULL
    UNION SELECT site_id::text, COALESCE(cluster_id, '') FROM agent_state WHERE fleet_id = $1
)
SELECT t.site, t.cluster, COALESCE(s.labels, '{}'::jsonb)
FROM t LEFT JOIN sites s ON s.fleet_id = $1 AND s.id = t.site
WHERE $2 = '' OR (t.site = $2 AND t.cluster = $3)
ORDER BY 1, 2`

// Targets lists fleet's targets, ordered by site and cluster.
func (s *RenderTargets) Targets(ctx context.Context, fleet string) ([]desired.Target, error) {
	return s.query(ctx, fleet, "", "")
}

// Target returns one target with its site's labels, or render.ErrNotFound.
func (s *RenderTargets) Target(ctx context.Context, id render.TargetID) (desired.Target, error) {
	if id.Site == "" {
		return desired.Target{}, render.ErrNotFound
	}
	ts, err := s.query(ctx, id.Fleet, id.Site, id.Cluster)
	if err != nil {
		return desired.Target{}, err
	}
	if len(ts) == 0 {
		return desired.Target{}, render.ErrNotFound
	}
	return ts[0], nil
}

func (s *RenderTargets) query(ctx context.Context, fleet, site, cluster string) ([]desired.Target, error) {
	rows, err := s.Pool.Query(ctx, renderTargetsSQL, fleet, site, cluster)
	if err != nil {
		return nil, fmt.Errorf("listing the targets of %s: %w", fleet, err)
	}
	defer rows.Close()
	var out []desired.Target
	for rows.Next() {
		var t desired.Target
		var labels []byte
		if err = rows.Scan(&t.Site, &t.Cluster, &labels); err != nil {
			return nil, fmt.Errorf("reading the targets of %s: %w", fleet, err)
		}
		if err = json.Unmarshal(labels, &t.SiteLabels); err != nil {
			return nil, fmt.Errorf("decoding the labels of %s/%s: %w", fleet, t.Site, err)
		}
		out = append(out, t)
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("listing the targets of %s: %w", fleet, err)
	}
	return out, nil
}
