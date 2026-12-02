package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/garymackenzie/blueprint/internal/hub/inventory"
)

// ErrSiteNotFound means no such site (or not one the caller may see).
var ErrSiteNotFound = errors.New("site not found")

// Inventory answers the read API's queries (#27).
type Inventory struct {
	Pool       *pgxpool.Pool
	Thresholds inventory.Thresholds // DefaultThresholds if zero
	Now        func() time.Time
}

func (s *Inventory) cutoffs() (online, stale time.Time) {
	now := time.Now()
	if s.Now != nil {
		now = s.Now()
	}
	t := s.Thresholds
	if t.Online == 0 {
		t = inventory.DefaultThresholds
	}
	return now.Add(-t.Online), now.Add(-t.Stale)
}

func scopeArg(sc inventory.Scope) []string {
	if sc.Fleets == nil {
		return []string{}
	}
	return sc.Fleets
}

// likePattern makes a case-insensitive "contains" pattern, escaping LIKE's
// wildcards.
func likePattern(s string) string {
	if s == "" {
		return ""
	}
	return "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s) + "%"
}

// siteRows is every site (from inventory and from agents that reported) with
// its roll-up. $1 online cutoff, $2 stale cutoff, $3 fleets in scope.
const siteRows = `
WITH all_sites AS (
    SELECT fleet_id::text, id::text AS site_id FROM sites
    UNION
    SELECT fleet_id::text, site_id::text FROM agent_state
), agg AS (
    SELECT fleet_id::text, site_id::text,
           count(*) AS agents,
           count(*) FILTER (WHERE last_seen_at >= $1) AS online,
           count(*) FILTER (WHERE last_seen_at < $1 AND last_seen_at >= $2) AS stale,
           count(*) FILTER (WHERE last_seen_at IS NULL OR last_seen_at < $2) AS offline,
           max(last_seen_at) AS last_seen
      FROM agent_state GROUP BY 1, 2
), cl AS (
    SELECT fleet_id::text, site_id::text, count(*) AS n FROM clusters GROUP BY 1, 2
), nd AS (
    SELECT fleet_id::text, site_id::text, count(*) AS n FROM nodes GROUP BY 1, 2
), site_rows AS (
    SELECT a.fleet_id, a.site_id, COALESCE(s.labels, '{}'::jsonb) AS labels,
           COALESCE(cl.n, 0) AS clusters, COALESCE(nd.n, 0) AS nodes,
           COALESCE(g.agents, 0) AS agents, COALESCE(g.online, 0) AS online,
           COALESCE(g.stale, 0) AS stale, COALESCE(g.offline, 0) AS offline, g.last_seen,
           CASE WHEN COALESCE(g.agents, 0) = 0 THEN 'unknown'
                WHEN g.online = g.agents THEN 'online'
                WHEN g.online = 0 THEN 'offline'
                ELSE 'degraded' END AS status
      FROM all_sites a
      LEFT JOIN sites s ON s.fleet_id::text = a.fleet_id AND s.id::text = a.site_id
      LEFT JOIN agg g ON g.fleet_id = a.fleet_id AND g.site_id = a.site_id
      LEFT JOIN cl ON cl.fleet_id = a.fleet_id AND cl.site_id = a.site_id
      LEFT JOIN nd ON nd.fleet_id = a.fleet_id AND nd.site_id = a.site_id
     WHERE cardinality($3::text[]) = 0 OR a.fleet_id = ANY($3::text[])
)`

func scanSite(row pgx.Row) (inventory.Site, error) {
	var (
		s        inventory.Site
		labels   []byte
		lastSeen *time.Time
		status   string
	)
	if err := row.Scan(&s.Fleet, &s.Name, &labels, &s.Clusters, &s.Nodes, &s.Agents.Total, &s.Agents.Online,
		&s.Agents.Stale, &s.Agents.Offline, &lastSeen, &status); err != nil {
		return s, err
	}
	s.Labels = map[string]string{}
	var raw map[string]any
	if json.Unmarshal(labels, &raw) == nil {
		for k, v := range raw {
			s.Labels[k] = fmt.Sprint(v)
		}
	}
	s.Location = inventory.LocationOf(s.Labels)
	s.LastSeen, s.Status = lastSeen, inventory.SiteStatus(status)
	return s, nil
}

const siteColumns = `fleet_id, site_id, labels, clusters, nodes, agents, online, stale, offline, last_seen, status`

// Sites returns a page of sites and the cursor of the next page ("" if last).
func (s *Inventory) Sites(ctx context.Context, q inventory.SiteQuery) ([]inventory.Site, string, error) {
	online, stale := s.cutoffs()
	limit := inventory.ClampLimit(q.Limit)
	rows, err := s.Pool.Query(ctx, siteRows+`
SELECT `+siteColumns+` FROM site_rows
 WHERE ($4 = '' OR fleet_id = $4)
   AND ($5 = '' OR fleet_id ILIKE $5 OR site_id ILIKE $5 OR labels::text ILIKE $5)
   AND ($6 = '' OR status = $6)
   AND (fleet_id, site_id) > ($7, $8)
 ORDER BY fleet_id, site_id
 LIMIT $9`, online, stale, scopeArg(q.Scope), q.Fleet, likePattern(q.Search), string(q.Status), q.After.Fleet, q.After.Site, limit+1)
	if err != nil {
		return nil, "", fmt.Errorf("listing sites: %w", err)
	}
	defer rows.Close()
	var out []inventory.Site
	for rows.Next() {
		site, err := scanSite(rows)
		if err != nil {
			return nil, "", fmt.Errorf("listing sites: %w", err)
		}
		out = append(out, site)
	}
	if err := rows.Err(); err != nil {
		return nil, "", fmt.Errorf("listing sites: %w", err)
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		last := out[limit-1]
		next = inventory.EncodeCursor(inventory.SiteCursor{Fleet: last.Fleet, Site: last.Name})
	}
	return out, next, nil
}

// Summary returns the fleet overview within scope.
func (s *Inventory) Summary(ctx context.Context, sc inventory.Scope) (inventory.Summary, error) {
	online, stale := s.cutoffs()
	sum := inventory.Summary{ByStatus: map[inventory.SiteStatus]int{
		inventory.SiteOnline: 0, inventory.SiteDegraded: 0, inventory.SiteOffline: 0, inventory.SiteUnknown: 0,
	}}
	rows, err := s.Pool.Query(ctx, siteRows+`
SELECT status, count(*), count(DISTINCT fleet_id), sum(clusters), sum(nodes), sum(agents), sum(online), sum(stale), sum(offline)
  FROM site_rows GROUP BY status`, online, stale, scopeArg(sc))
	if err != nil {
		return sum, fmt.Errorf("summarising fleet: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			status                               string
			sites, fleets                        int
			clusters, nodes, agents, on, st, off int
		)
		if err = rows.Scan(&status, &sites, &fleets, &clusters, &nodes, &agents, &on, &st, &off); err != nil {
			return sum, fmt.Errorf("summarising fleet: %w", err)
		}
		sum.ByStatus[inventory.SiteStatus(status)] = sites
		sum.Sites += sites
		sum.Clusters += clusters
		sum.Nodes += nodes
		sum.Agents.Total += agents
		sum.Agents.Online += on
		sum.Agents.Stale += st
		sum.Agents.Offline += off
	}
	if err = rows.Err(); err != nil {
		return sum, fmt.Errorf("summarising fleet: %w", err)
	}
	err = s.Pool.QueryRow(ctx, `
SELECT (SELECT count(*) FROM (SELECT fleet_id FROM sites UNION SELECT fleet_id FROM agent_state) f
         WHERE cardinality($1::text[]) = 0 OR f.fleet_id::text = ANY($1::text[])),
       (SELECT count(*) FROM observed_resources r JOIN agent_state a USING (agent_id)
         WHERE cardinality($1::text[]) = 0 OR a.fleet_id::text = ANY($1::text[]))`, scopeArg(sc)).Scan(&sum.Fleets, &sum.Resources)
	if err != nil {
		return sum, fmt.Errorf("summarising fleet: %w", err)
	}
	return sum, nil
}

// Site returns one site and its agents.
func (s *Inventory) Site(ctx context.Context, sc inventory.Scope, fleet, site string) (inventory.SiteDetail, error) {
	if !sc.Sees(fleet) {
		return inventory.SiteDetail{}, ErrSiteNotFound
	}
	online, stale := s.cutoffs()
	row := s.Pool.QueryRow(ctx, siteRows+`SELECT `+siteColumns+` FROM site_rows WHERE fleet_id = $4 AND site_id = $5`,
		online, stale, scopeArg(sc), fleet, site)
	base, err := scanSite(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return inventory.SiteDetail{}, ErrSiteNotFound
	}
	if err != nil {
		return inventory.SiteDetail{}, fmt.Errorf("reading site: %w", err)
	}
	d := inventory.SiteDetail{Site: base, Agents: []inventory.Agent{}}
	rows, err := s.Pool.Query(ctx, `
SELECT a.fleet_id, a.site_id, COALESCE(a.cluster_id, ''), COALESCE(a.node_id, ''), a.mode, a.last_seen_at, a.last_full_sync_at,
       COALESCE(a.generation, 0), a.generation IS NULL OR a.resync_requested_at IS NOT NULL, COALESCE(a.resync_reason, ''),
       (SELECT count(*) FROM observed_resources r WHERE r.agent_id = a.agent_id), a.path, COALESCE(a.via_agent_id, '')
  FROM agent_state a WHERE a.fleet_id = $1 AND a.site_id = $2
 ORDER BY a.mode, a.cluster_id NULLS FIRST, a.node_id NULLS FIRST`, fleet, site)
	if err != nil {
		return d, fmt.Errorf("reading site agents: %w", err)
	}
	defer rows.Close()
	now := time.Now()
	if s.Now != nil {
		now = s.Now()
	}
	th := s.Thresholds
	if th.Online == 0 {
		th = inventory.DefaultThresholds
	}
	for rows.Next() {
		var (
			a              inventory.Agent
			seen, fullSync *time.Time
			via            string
		)
		if err = rows.Scan(&a.Fleet, &a.Site, &a.Cluster, &a.Node, &a.Mode, &seen, &fullSync, &a.Generation, &a.Syncing, &a.ResyncReason, &a.Resources, &a.Path, &via); err != nil {
			return d, fmt.Errorf("reading site agents: %w", err)
		}
		a.LastSeen, a.LastFullSync = seen, fullSync
		a.Status = th.Of(timeOrZero(seen), now)
		a.Via = agentRef(via)
		d.Agents = append(d.Agents, a)
	}
	if err = rows.Err(); err != nil {
		return d, fmt.Errorf("reading site agents: %w", err)
	}
	if d.Relay, err = s.siteRelay(ctx, fleet, site); err != nil {
		return d, err
	}
	return d, nil
}

// agentRef turns an agent key (fleet/site/cluster/node) into a reference
// within its site; nil for an empty key.
func agentRef(key string) *inventory.AgentRef {
	parts := strings.Split(key, "/")
	if key == "" || len(parts) != 4 {
		return nil
	}
	return &inventory.AgentRef{Cluster: parts[2], Node: parts[3]}
}

// siteRelay reads a site's relay assignment; nil if it never had one.
func (s *Inventory) siteRelay(ctx context.Context, fleet, site string) (*inventory.SiteRelay, error) {
	var (
		r     inventory.SiteRelay
		agent string
		epoch int64
		lost  *time.Time
	)
	err := s.Pool.QueryRow(ctx, `SELECT COALESCE(relay_agent_id, ''), relay_mode, trust, epoch, since, lost_at
		FROM site_relays WHERE fleet_id = $1 AND site_id = $2`, fleet, site).Scan(&agent, &r.Mode, &r.Trust, &epoch, &r.Since, &lost)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil //nolint:nilnil // no relay yet
	}
	if err != nil {
		return nil, fmt.Errorf("reading site relay: %w", err)
	}
	r.Agent, r.Epoch, r.Lost = agentRef(agent), uint64(epoch), lost != nil //nolint:gosec // epochs are positive
	return &r, nil
}

// SetSiteLabels merges labels into a site's (an empty value removes the
// label), creating the site if needed.
func (s *Inventory) SetSiteLabels(ctx context.Context, fleet, site string, labels map[string]string) (map[string]string, error) {
	set, del := map[string]string{}, []string{}
	for k, v := range labels {
		if v == "" {
			del = append(del, k)
		} else {
			set[k] = v
		}
	}
	setJSON, err := json.Marshal(set)
	if err != nil {
		return nil, fmt.Errorf("encoding labels: %w", err)
	}
	var out []byte
	err = pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, xerr := tx.Exec(ctx, `INSERT INTO fleets (id) VALUES ($1) ON CONFLICT DO NOTHING`, fleet); xerr != nil {
			return xerr
		}
		return tx.QueryRow(ctx, `
INSERT INTO sites (fleet_id, id, labels) VALUES ($1, $2, $3::jsonb)
ON CONFLICT (fleet_id, id) DO UPDATE SET labels = (sites.labels || $3::jsonb) - $4::text[]
RETURNING labels`, fleet, site, setJSON, del).Scan(&out)
	})
	if err != nil {
		return nil, fmt.Errorf("setting site labels: %w", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, fmt.Errorf("decoding site labels: %w", err)
	}
	res := make(map[string]string, len(raw))
	for k, v := range raw {
		res[k] = fmt.Sprint(v)
	}
	return res, nil
}

// agentKey is the agent_state key ("fleet/site/cluster/node").
func agentKey(fleet, site, cluster, node string) string {
	return fleet + "/" + site + "/" + cluster + "/" + node
}

// Resources returns a page of an agent's resources, the cursor of the next
// page, and counts by layer and kind.
func (s *Inventory) Resources(ctx context.Context, sc inventory.Scope, fleet, site, cluster, node string, q inventory.ResourceQuery) ([]inventory.Resource, string, []inventory.Facet, error) {
	if !sc.Sees(fleet) {
		return nil, "", nil, ErrSiteNotFound
	}
	key := agentKey(fleet, site, cluster, node)
	var exists bool
	if err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM agent_state WHERE agent_id = $1)`, key).Scan(&exists); err != nil {
		return nil, "", nil, fmt.Errorf("reading agent: %w", err)
	}
	if !exists {
		return nil, "", nil, ErrSiteNotFound
	}
	limit := inventory.ClampLimit(q.Limit)
	c := q.After
	rows, err := s.Pool.Query(ctx, `
SELECT layer, api_version, kind, namespace, name, resource_version, updated_at FROM observed_resources
 WHERE agent_id = $1 AND ($2 = 0 OR layer = $2) AND ($3 = '' OR kind = $3)
   AND ($4 = '' OR name ILIKE $4 OR namespace ILIKE $4)
   AND (layer, api_version, kind, namespace, name) > ($5, $6, $7, $8, $9)
 ORDER BY layer, api_version, kind, namespace, name
 LIMIT $10`, key, q.Layer, q.Kind, likePattern(q.Search), c.Layer, c.APIVersion, c.Kind, c.Namespace, c.Name, limit+1)
	if err != nil {
		return nil, "", nil, fmt.Errorf("listing resources: %w", err)
	}
	var out []inventory.Resource
	for rows.Next() {
		var r inventory.Resource
		if err = rows.Scan(&r.Layer, &r.APIVersion, &r.Kind, &r.Namespace, &r.Name, &r.Version, &r.UpdatedAt); err != nil {
			rows.Close()
			return nil, "", nil, fmt.Errorf("listing resources: %w", err)
		}
		out = append(out, r)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, "", nil, fmt.Errorf("listing resources: %w", err)
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		l := out[limit-1]
		next = inventory.EncodeCursor(inventory.ResourceCursor{Layer: l.Layer, APIVersion: l.APIVersion, Kind: l.Kind, Namespace: l.Namespace, Name: l.Name})
	}
	facets := []inventory.Facet{}
	frows, err := s.Pool.Query(ctx, `SELECT layer, kind, count(*) FROM observed_resources WHERE agent_id = $1 GROUP BY layer, kind ORDER BY layer, kind`, key)
	if err != nil {
		return nil, "", nil, fmt.Errorf("counting resources: %w", err)
	}
	defer frows.Close()
	for frows.Next() {
		var f inventory.Facet
		if err := frows.Scan(&f.Layer, &f.Kind, &f.Count); err != nil {
			return nil, "", nil, fmt.Errorf("counting resources: %w", err)
		}
		facets = append(facets, f)
	}
	if err := frows.Err(); err != nil {
		return nil, "", nil, fmt.Errorf("counting resources: %w", err)
	}
	return out, next, facets, nil
}

// Resource returns one resource's (redacted) body.
func (s *Inventory) Resource(ctx context.Context, sc inventory.Scope, fleet, site, cluster, node string, layer int, apiVersion, kind, namespace, name string) (inventory.Resource, json.RawMessage, error) {
	if !sc.Sees(fleet) {
		return inventory.Resource{}, nil, ErrSiteNotFound
	}
	r := inventory.Resource{Layer: layer, APIVersion: apiVersion, Kind: kind, Namespace: namespace, Name: name}
	var body []byte
	err := s.Pool.QueryRow(ctx, `SELECT resource_version, updated_at, body FROM observed_resources
		WHERE agent_id = $1 AND layer = $2 AND api_version = $3 AND kind = $4 AND namespace = $5 AND name = $6`,
		agentKey(fleet, site, cluster, node), layer, apiVersion, kind, namespace, name).Scan(&r.Version, &r.UpdatedAt, &body)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, nil, ErrSiteNotFound
	}
	if err != nil {
		return r, nil, fmt.Errorf("reading resource: %w", err)
	}
	return r, body, nil
}
