package scale

import (
	"bytes"
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/store"
	"github.com/garymackenzie/blueprint/internal/sim"
)

// HubAgentID is the hub's agent ID for a simulated identity: the lab hub
// registers a node agent by fleet, site and node (no cluster), and a cluster
// agent by fleet, site and cluster.
func HubAgentID(id *agentv1.Identity) string {
	if id.GetNode() != "" {
		return store.AgentKey(&agentv1.Identity{Fleet: id.GetFleet(), Site: id.GetSite(), Node: id.GetNode()})
	}
	return store.AgentKey(&agentv1.Identity{Fleet: id.GetFleet(), Site: id.GetSite(), Cluster: id.GetCluster()})
}

// Stored is what the hub holds for one agent.
type Stored struct {
	Known         bool // a complete snapshot has been applied
	Generation    uint64
	Hash          []byte
	ResyncPending bool
	LastFullSync  time.Time
}

// ReadAgents reads every agent of fleet from the hub's observed-state store.
func ReadAgents(ctx context.Context, pool *pgxpool.Pool, fleet string) (map[string]Stored, error) {
	rows, err := pool.Query(ctx, `SELECT agent_id, generation, state_hash, resync_requested_at IS NOT NULL, last_full_sync_at
  FROM agent_state WHERE fleet_id = $1`, fleet)
	if err != nil {
		return nil, fmt.Errorf("reading agent state: %w", err)
	}
	defer rows.Close()
	out := map[string]Stored{}
	for rows.Next() {
		var (
			id       string
			gen      *int64
			st       Stored
			lastFull *time.Time
		)
		if err := rows.Scan(&id, &gen, &st.Hash, &st.ResyncPending, &lastFull); err != nil {
			return nil, fmt.Errorf("reading agent state: %w", err)
		}
		if gen != nil {
			st.Known, st.Generation = true, uint64(*gen) //nolint:gosec // generations are non-negative
		}
		if lastFull != nil {
			st.LastFullSync = *lastFull
		}
		out[id] = st
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading agent state: %w", err)
	}
	return out, nil
}

// ReadStoredTimes returns when the hub first stored each generation of the
// fleet's agents since since, from the append-only change history.
func ReadStoredTimes(ctx context.Context, pool *pgxpool.Pool, fleet string, since time.Time) (map[AgentGen]time.Time, error) {
	rows, err := pool.Query(ctx, `SELECT agent_id, generation, min(recorded_at) FROM observed_history
  WHERE left(agent_id, length($1) + 1) = $1 || '/' AND recorded_at >= $2 GROUP BY agent_id, generation`, fleet, since)
	if err != nil {
		return nil, fmt.Errorf("reading history: %w", err)
	}
	defer rows.Close()
	out := map[AgentGen]time.Time{}
	for rows.Next() {
		var (
			k   AgentGen
			gen int64
			at  time.Time
		)
		if err := rows.Scan(&k.Agent, &gen, &at); err != nil {
			return nil, fmt.Errorf("reading history: %w", err)
		}
		k.Generation = uint64(gen) //nolint:gosec // generations are non-negative
		out[k] = at
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading history: %w", err)
	}
	return out, nil
}

// InSync reports whether the hub holds exactly the agent's current state:
// the same generation and hash, and no resync pending. The hash is computed
// by the hub from what it stored, so equal hashes mean equal content.
func InSync(a *sim.Agent, st Stored, ok bool) bool {
	gen, hash := a.Version()
	return ok && st.Known && !st.ResyncPending && st.Generation == gen && bytes.Equal(st.Hash, hash)
}
