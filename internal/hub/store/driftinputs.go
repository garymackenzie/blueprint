package store

import (
	"context"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/garymackenzie/blueprint/internal/hub/drift"
	"github.com/garymackenzie/blueprint/internal/hub/invariants"
	"github.com/garymackenzie/blueprint/internal/hub/render"
)

// DriftInputs reads what the drift engine compares (#33, ADR-0026): a
// target's render and its agents' observed state, each read in one
// database snapshot so they agree.
type DriftInputs struct {
	Observed *Observed
	// StaleAfter: an agent not seen for longer is stale (three heartbeats).
	StaleAfter time.Duration
	// Locks holds TryWithTarget's lock transactions; nil uses Observed.Pool.
	// It must be a pool of its own, with a connection for every worker that
	// may hold a lock at once: fn reads through the main pool while the lock
	// is held, so sharing one pool deadlocks once the workers hold every
	// connection, and starves the API before that.
	Locks *pgxpool.Pool
}

// Probe reads id's render without its body and its agents' versions, and
// when the first change from those agents after since was stored (zero
// since: not looked for). Nothing rendered is render.ErrNotFound.
func (d *DriftInputs) Probe(ctx context.Context, id render.TargetID, since time.Time) (drift.Probe, error) {
	tx, err := d.Observed.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return drift.Probe{}, fmt.Errorf("reading the drift input of %v: %w", id, err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // read-only: nothing to commit

	var p drift.Probe
	if p.Render, err = getRender(ctx, tx, id, false); err != nil {
		return drift.Probe{}, err
	}
	var ids []string
	if p.Agents, _, ids, err = d.agents(ctx, tx, id); err != nil {
		return drift.Probe{}, err
	}
	if since.IsZero() || len(ids) == 0 {
		return p, nil
	}
	var first *time.Time
	if err = tx.QueryRow(ctx, `SELECT min(recorded_at) FROM observed_history
		WHERE agent_id = ANY($1::text[]) AND recorded_at > $2`, ids, since).Scan(&first); err != nil {
		return drift.Probe{}, fmt.Errorf("reading the observed changes of %v: %w", id, err)
	}
	if first != nil {
		p.ObservedSince = *first
	}
	return p, nil
}

// Load reads id's render with its body, its agents' versions and their
// current resources. Nothing rendered is render.ErrNotFound.
func (d *DriftInputs) Load(ctx context.Context, id render.TargetID) (drift.Loaded, error) {
	tx, err := d.Observed.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return drift.Loaded{}, fmt.Errorf("reading the drift input of %v: %w", id, err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // read-only: nothing to commit

	var l drift.Loaded
	if l.Render, err = getRender(ctx, tx, id, true); err != nil {
		return drift.Loaded{}, err
	}
	versions, agents, ids, err := d.agents(ctx, tx, id)
	if err != nil {
		return drift.Loaded{}, err
	}
	objects, err := targetObjects(ctx, tx, ids)
	if err != nil {
		return drift.Loaded{}, err
	}
	l.Agents, l.View = versions, invariants.NewView(agents, objects)
	return l, nil
}

// agents reads id's agents, as versions and as the invariants engine sees
// them, with their IDs, ordered by ID.
func (d *DriftInputs) agents(ctx context.Context, tx pgx.Tx, id render.TargetID) ([]drift.AgentVersion, []invariants.Agent, []string, error) {
	cutoff := d.Observed.now().Add(-d.StaleAfter)
	rows, err := tx.Query(ctx, `SELECT agent_id, mode, generation, state_hash, last_seen_at FROM agent_state
		WHERE fleet_id = $1 AND site_id = $2 AND cluster_id IS NOT DISTINCT FROM $3::text ORDER BY agent_id`,
		id.Fleet, id.Site, nullIfEmpty(id.Cluster))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("reading the agents of %v: %w", id, err)
	}
	defer rows.Close()
	var (
		versions []drift.AgentVersion
		agents   []invariants.Agent
		ids      []string
	)
	for rows.Next() {
		var (
			v          drift.AgentVersion
			mode       string
			generation *int64
			hash       []byte
			lastSeen   *time.Time
		)
		if err = rows.Scan(&v.ID, &mode, &generation, &hash, &lastSeen); err != nil {
			return nil, nil, nil, fmt.Errorf("reading the agents of %v: %w", id, err)
		}
		if generation != nil {
			v.Generation, v.Synced = *generation, true
		}
		v.StateHash = hex.EncodeToString(hash)
		v.Stale = lastSeen == nil || lastSeen.Before(cutoff)
		a := invariants.Agent{ID: v.ID, Mode: invariants.ModeNode, Synced: v.Synced, Stale: v.Stale}
		if mode == "cluster" {
			a.Mode = invariants.ModeCluster
		}
		versions, agents, ids = append(versions, v), append(agents, a), append(ids, v.ID)
	}
	if err = rows.Err(); err != nil {
		return nil, nil, nil, fmt.Errorf("reading the agents of %v: %w", id, err)
	}
	return versions, agents, ids, nil
}

// TryWithTarget runs fn holding id's drift lock, a transaction-scoped
// advisory lock, so two replicas never compare one target at once. It
// reports false, without running fn, if another holds it.
func (d *DriftInputs) TryWithTarget(ctx context.Context, id render.TargetID, fn func(ctx context.Context) error) (bool, error) {
	locks := d.Locks
	if locks == nil {
		locks = d.Observed.Pool
	}
	tx, err := locks.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("taking the drift lock of %v: %w", id, err)
	}
	defer func() { _ = tx.Rollback(ctx) }() // releases the lock
	var ok bool
	key := "bp:drift:" + id.Fleet + "/" + id.Site + "/" + id.Cluster
	if err = tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0))`, key).Scan(&ok); err != nil {
		return false, fmt.Errorf("taking the drift lock of %v: %w", id, err)
	}
	if !ok {
		return false, nil
	}
	return true, fn(ctx)
}
