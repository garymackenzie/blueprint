package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/garymackenzie/blueprint/internal/hub/invariants"
)

// TargetView is the observed state of one desired-state target for the
// invariants engine (#32, ADR-0025): every agent of fleet/site/cluster
// (cluster "" is the site's nodes that haven't joined a cluster) with
// whether it has a complete snapshot, and their current resources. An
// agent not seen within staleAfter is marked stale. Agents and resources
// are read in one snapshot of the database, so they agree.
func (o *Observed) TargetView(ctx context.Context, fleet, site, cluster string, staleAfter time.Duration) (invariants.View, error) {
	tx, err := o.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("reading target state: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // read-only: nothing to commit

	agents, err := targetAgents(ctx, tx, fleet, site, cluster, o.now().Add(-staleAfter))
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(agents))
	for i, a := range agents {
		ids[i] = a.ID
	}
	objects, err := targetObjects(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	return invariants.NewView(agents, objects), nil
}

func targetAgents(ctx context.Context, tx pgx.Tx, fleet, site, cluster string, cutoff time.Time) ([]invariants.Agent, error) {
	rows, err := tx.Query(ctx, `SELECT agent_id, mode, generation IS NOT NULL, last_seen_at FROM agent_state
		WHERE fleet_id = $1 AND site_id = $2 AND cluster_id IS NOT DISTINCT FROM $3::text ORDER BY agent_id`,
		fleet, site, nullIfEmpty(cluster))
	if err != nil {
		return nil, fmt.Errorf("reading target agents: %w", err)
	}
	defer rows.Close()
	var out []invariants.Agent
	for rows.Next() {
		var (
			a        invariants.Agent
			mode     string
			lastSeen *time.Time
		)
		if err := rows.Scan(&a.ID, &mode, &a.Synced, &lastSeen); err != nil {
			return nil, fmt.Errorf("reading target agents: %w", err)
		}
		a.Mode = invariants.ModeNode
		if mode == "cluster" {
			a.Mode = invariants.ModeCluster
		}
		a.Stale = lastSeen == nil || lastSeen.Before(cutoff)
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading target agents: %w", err)
	}
	return out, nil
}

func targetObjects(ctx context.Context, tx pgx.Tx, agents []string) ([]invariants.Object, error) {
	if len(agents) == 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `SELECT agent_id, api_version, kind, namespace, name, body FROM observed_resources
		WHERE agent_id = ANY($1::text[])`, agents)
	if err != nil {
		return nil, fmt.Errorf("reading target resources: %w", err)
	}
	defer rows.Close()
	var out []invariants.Object
	for rows.Next() {
		var (
			obj  invariants.Object
			body []byte
		)
		if err := rows.Scan(&obj.Agent, &obj.APIVersion, &obj.Kind, &obj.Namespace, &obj.Name, &body); err != nil {
			return nil, fmt.Errorf("reading target resources: %w", err)
		}
		obj.Body = json.RawMessage(body)
		out = append(out, obj)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading target resources: %w", err)
	}
	return out, nil
}
