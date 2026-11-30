package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/registration"
	"github.com/garymackenzie/blueprint/internal/hub/state"
	"github.com/garymackenzie/blueprint/internal/protocol"
)

// Observed is the Postgres store for agents' observed state (#26,
// ADR-0010). Every change to an agent's state first locks its agent_state
// row, so changes for one agent are applied one at a time, whichever ingest
// worker or replica handles them.
type Observed struct {
	Pool   *pgxpool.Pool
	Policy state.Policy
	// Now is the clock (tests replace it). Default time.Now.
	Now func() time.Time
}

// ErrNotFound means the hub holds no state for the agent.
var ErrNotFound = errors.New("not found")

// ErrInvalidResource means a reported resource can't be stored (its body
// isn't JSON). The whole delta or snapshot is refused, unchanged.
var ErrInvalidResource = errors.New("invalid resource")

// SnapshotResult says what happened to a snapshot chunk.
type SnapshotResult int

// Snapshot results.
const (
	// SnapshotPending: chunk kept; others of the same snapshot are missing.
	SnapshotPending SnapshotResult = iota + 1
	// SnapshotApplied: the snapshot was complete and replaced the state.
	SnapshotApplied
	// SnapshotDuplicate: this snapshot was already applied.
	SnapshotDuplicate
	// SnapshotCorrupt: complete, but its resources don't match its hash;
	// discarded (ask the agent again).
	SnapshotCorrupt
)

// AgentState is the stored summary for one agent.
type AgentState struct {
	ID                *agentv1.Identity
	Mode              agentv1.AgentMode
	Known             bool
	Generation        uint64
	Hash              protocol.StateHash
	SnapshotID        string
	LastSeen          time.Time
	LastFullSync      time.Time
	ResyncRequestedAt time.Time
	ResyncReason      string
}

// AgentKey is the canonical agent_id: "fleet/site/cluster/node".
func AgentKey(id *agentv1.Identity) string { return registration.IdentityKey(id) }

func (o *Observed) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

func (o *Observed) policy() state.Policy {
	if o.Policy == (state.Policy{}) {
		return state.DefaultPolicy
	}
	return o.Policy
}

func timeOrZero(t *time.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return *t
}

// lockAgent creates the agent's row if needed, locks it and returns the
// stored state.
func lockAgent(ctx context.Context, tx pgx.Tx, id *agentv1.Identity, mode agentv1.AgentMode) (state.Current, string, error) {
	key := AgentKey(id)
	if _, err := tx.Exec(ctx, `INSERT INTO agent_state (agent_id, fleet_id, site_id, cluster_id, node_id, mode)
		VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT (agent_id) DO NOTHING`,
		key, id.GetFleet(), id.GetSite(), nullIfEmpty(id.GetCluster()), nullIfEmpty(id.GetNode()), modeName(mode)); err != nil {
		return state.Current{}, "", fmt.Errorf("creating agent state: %w", err)
	}
	var (
		gen               *int64
		hash              []byte
		snapshotID        *string
		behind, requested *time.Time
	)
	if err := tx.QueryRow(ctx, `SELECT generation, state_hash, snapshot_id, behind_since, resync_requested_at
		FROM agent_state WHERE agent_id = $1 FOR UPDATE`, key).Scan(&gen, &hash, &snapshotID, &behind, &requested); err != nil {
		return state.Current{}, "", fmt.Errorf("locking agent state: %w", err)
	}
	cur := state.Current{BehindSince: timeOrZero(behind), ResyncRequestedAt: timeOrZero(requested)}
	if gen != nil {
		cur.Known = true
		cur.Generation = uint64(*gen) //nolint:gosec // generations are stored from uint64 and never negative
		cur.Hash, _ = protocol.ParseStateHash(hash)
	}
	sid := ""
	if snapshotID != nil {
		sid = *snapshotID
	}
	return cur, sid, nil
}

// inTx runs fn in a transaction, committing if it returns nil.
func (o *Observed) inTx(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := o.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err = fn(tx); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return fmt.Errorf("committing: %w", err)
	}
	return nil
}

func gen64(g uint64) int64 { return int64(g) } //nolint:gosec // generations stay far below 2^63

const upsertResource = `INSERT INTO observed_resources
	(agent_id, layer, api_version, kind, namespace, name, resource_version, body, generation, updated_at)
	VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
	ON CONFLICT (agent_id, layer, api_version, kind, namespace, name)
	DO UPDATE SET resource_version = EXCLUDED.resource_version, body = EXCLUDED.body,
		generation = EXCLUDED.generation, updated_at = EXCLUDED.updated_at`

const deleteResource = `DELETE FROM observed_resources
	WHERE agent_id = $1 AND layer = $2 AND api_version = $3 AND kind = $4 AND namespace = $5 AND name = $6`

const insertHistory = `INSERT INTO observed_history
	(agent_id, recorded_at, generation, op, layer, api_version, kind, namespace, name, resource_version, body)
	VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`

// keyArgs are a resource key's columns.
func keyArgs(k *agentv1.ResourceKey) []any {
	return []any{int16(k.GetLayer()), k.GetApiVersion(), k.GetKind(), k.GetNamespace(), k.GetName()} //nolint:gosec // layer enum is tiny
}

func checkJSON(resources ...*agentv1.Resource) error {
	for _, r := range resources {
		if !json.Valid(r.GetJson()) {
			return fmt.Errorf("%w: %s body is not JSON", ErrInvalidResource, protocol.ResourceKeyString(r.GetKey()))
		}
	}
	return nil
}

// queueUpsert and queueDelete add a change and its history entry to b.
func queueUpsert(b *pgx.Batch, agent string, r *agentv1.Resource, gen int64, at time.Time) {
	k := keyArgs(r.GetKey())
	b.Queue(upsertResource, append(append([]any{agent}, k...), r.GetResourceVersion(), r.GetJson(), gen, at)...)
	b.Queue(insertHistory, append(append([]any{agent, at, gen, "upsert"}, k...), r.GetResourceVersion(), r.GetJson())...)
}

func queueDelete(b *pgx.Batch, agent string, k *agentv1.ResourceKey, rv string, gen int64, at time.Time) {
	ka := keyArgs(k)
	b.Queue(deleteResource, append([]any{agent}, ka...)...)
	b.Queue(insertHistory, append(append([]any{agent, at, gen, "delete"}, ka...), rv, nil)...)
}

func sendBatch(ctx context.Context, tx pgx.Tx, b *pgx.Batch) error {
	if b.Len() == 0 {
		return nil
	}
	if err := tx.SendBatch(ctx, b).Close(); err != nil {
		return fmt.Errorf("writing observed state: %w", err)
	}
	return nil
}

// storedVersions returns the agent's current resources by key string.
func storedVersions(ctx context.Context, tx pgx.Tx, agent string) (map[string]storedKey, error) {
	rows, err := tx.Query(ctx, `SELECT layer, api_version, kind, namespace, name, resource_version
		FROM observed_resources WHERE agent_id = $1`, agent)
	if err != nil {
		return nil, fmt.Errorf("reading stored resources: %w", err)
	}
	defer rows.Close()
	out := map[string]storedKey{}
	for rows.Next() {
		var (
			layer int16
			k     agentv1.ResourceKey
			rv    string
		)
		if err = rows.Scan(&layer, &k.ApiVersion, &k.Kind, &k.Namespace, &k.Name, &rv); err != nil {
			return nil, fmt.Errorf("reading stored resources: %w", err)
		}
		k.Layer = agentv1.Layer(layer)
		out[protocol.ResourceKeyString(&k)] = storedKey{key: &k, rv: rv}
	}
	return out, rows.Err()
}

type storedKey struct {
	key *agentv1.ResourceKey
	rv  string
}

// queueChanges adds a delta's changes to b, updating stored as it goes, and
// returns the new state hash.
func queueChanges(b *pgx.Batch, agent string, hash protocol.StateHash, stored map[string]storedKey,
	changes []*agentv1.Change, gen int64, at time.Time,
) protocol.StateHash {
	for _, c := range changes {
		r := c.GetResource()
		ks := protocol.ResourceKeyString(r.GetKey())
		old, had := stored[ks]
		switch c.GetOp() {
		case agentv1.Change_OP_UPSERT:
			if had {
				hash.Remove(old.key, old.rv)
			}
			hash.Add(r.GetKey(), r.GetResourceVersion())
			queueUpsert(b, agent, r, gen, at)
			stored[ks] = storedKey{key: r.GetKey(), rv: r.GetResourceVersion()}
		case agentv1.Change_OP_DELETE:
			if !had {
				continue // already gone
			}
			hash.Remove(old.key, old.rv)
			queueDelete(b, agent, old.key, old.rv, gen, at)
			delete(stored, ks)
		default:
			continue // unknown op from a newer agent: ignore it
		}
	}
	return hash
}

// ApplyDelta applies d if it follows on from the stored state, and returns
// what was decided. Only DeltaApply changes anything.
func (o *Observed) ApplyDelta(ctx context.Context, id *agentv1.Identity, mode agentv1.AgentMode, d *agentv1.StateDelta) (state.DeltaDecision, error) {
	var dec state.DeltaDecision
	err := o.inTx(ctx, func(tx pgx.Tx) error {
		cur, _, err := lockAgent(ctx, tx, id, mode)
		if err != nil {
			return err
		}
		if dec = state.ClassifyDelta(cur, d); dec != state.DeltaApply {
			return nil
		}
		var upserts []*agentv1.Resource
		for _, c := range d.GetChanges() {
			if c.GetOp() == agentv1.Change_OP_UPSERT {
				upserts = append(upserts, c.GetResource())
			}
		}
		if err = checkJSON(upserts...); err != nil {
			return err
		}
		agent, at, gen := AgentKey(id), o.now(), gen64(d.GetGeneration())
		stored, err := storedVersions(ctx, tx, agent)
		if err != nil {
			return err
		}
		b := &pgx.Batch{}
		hash := queueChanges(b, agent, cur.Hash, stored, d.GetChanges(), gen, at)
		b.Queue(`UPDATE agent_state SET generation = $2, state_hash = $3, last_seen_at = $4, updated_at = $4
			WHERE agent_id = $1`, agent, gen, hash.Bytes(), at)
		return sendBatch(ctx, tx, b)
	})
	return dec, err
}

// AddSnapshotChunk stores one chunk; when the snapshot is complete and
// intact it replaces the agent's state in the same transaction. A complete
// snapshot is authoritative whatever its generation (agents may restart from
// generation 1). History records only what actually changed.
func (o *Observed) AddSnapshotChunk(ctx context.Context, id *agentv1.Identity, mode agentv1.AgentMode, s *agentv1.StateSnapshot) (SnapshotResult, error) {
	var res SnapshotResult
	err := o.inTx(ctx, func(tx pgx.Tx) error {
		cur, lastSnapshot, err := lockAgent(ctx, tx, id, mode)
		if err != nil {
			return err
		}
		agent := AgentKey(id)
		if cur.Known && s.GetSnapshotId() == lastSnapshot {
			res = SnapshotDuplicate
			return nil
		}
		raw, err := proto.Marshal(s)
		if err != nil {
			return fmt.Errorf("encoding snapshot chunk: %w", err)
		}
		if _, err = tx.Exec(ctx, `INSERT INTO snapshot_chunks
			(agent_id, snapshot_id, chunk_index, chunk_count, generation, state_hash, chunk, received_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8) ON CONFLICT DO NOTHING`,
			agent, s.GetSnapshotId(), int32(s.GetChunkIndex()), int32(s.GetChunkCount()), //nolint:gosec // chunk counts are small
			gen64(s.GetGeneration()), s.GetStateHash(), raw, o.now()); err != nil {
			return fmt.Errorf("storing snapshot chunk: %w", err)
		}
		chunks, err := loadChunks(ctx, tx, agent, s.GetSnapshotId(), s.GetChunkCount())
		if err != nil || chunks == nil {
			res = SnapshotPending
			return err
		}
		res, err = o.applySnapshot(ctx, tx, agent, chunks)
		return err
	})
	return res, err
}

// loadChunks returns the snapshot's chunks in order, or nil if some are missing.
func loadChunks(ctx context.Context, tx pgx.Tx, agent, snapshotID string, count uint32) ([]*agentv1.StateSnapshot, error) {
	rows, err := tx.Query(ctx, `SELECT chunk FROM snapshot_chunks
		WHERE agent_id = $1 AND snapshot_id = $2 AND chunk_count = $3 ORDER BY chunk_index`,
		agent, snapshotID, int32(count)) //nolint:gosec // chunk counts are small
	if err != nil {
		return nil, fmt.Errorf("reading snapshot chunks: %w", err)
	}
	defer rows.Close()
	var out []*agentv1.StateSnapshot
	for rows.Next() {
		var raw []byte
		if err = rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("reading snapshot chunks: %w", err)
		}
		c := &agentv1.StateSnapshot{}
		if err = proto.Unmarshal(raw, c); err != nil {
			return nil, fmt.Errorf("decoding snapshot chunk: %w", err)
		}
		out = append(out, c)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if uint32(len(out)) != count { //nolint:gosec // bounded by count
		return nil, nil
	}
	return out, nil
}

func (o *Observed) applySnapshot(ctx context.Context, tx pgx.Tx, agent string, chunks []*agentv1.StateSnapshot) (SnapshotResult, error) {
	last := chunks[len(chunks)-1]
	var resources []*agentv1.Resource
	for _, c := range chunks {
		resources = append(resources, c.GetResources()...)
	}
	// Whatever the outcome, these chunks (and older abandoned ones) are done.
	if _, err := tx.Exec(ctx, `DELETE FROM snapshot_chunks WHERE agent_id = $1`, agent); err != nil {
		return 0, fmt.Errorf("clearing snapshot chunks: %w", err)
	}
	if !state.CheckSnapshot(resources, last.GetStateHash()) {
		return SnapshotCorrupt, nil
	}
	if checkJSON(resources...) != nil {
		return SnapshotCorrupt, nil //nolint:nilerr // a bad body makes the snapshot corrupt; the store is fine
	}
	stored, err := storedVersions(ctx, tx, agent)
	if err != nil {
		return 0, err
	}
	at, gen := o.now(), gen64(last.GetGeneration())
	b := &pgx.Batch{}
	for _, r := range resources {
		ks := protocol.ResourceKeyString(r.GetKey())
		old, had := stored[ks]
		delete(stored, ks)
		if had && old.rv == r.GetResourceVersion() {
			continue // unchanged: no write, no history
		}
		queueUpsert(b, agent, r, gen, at)
	}
	for _, gone := range stored {
		queueDelete(b, agent, gone.key, gone.rv, gen, at)
	}
	b.Queue(`UPDATE agent_state SET generation = $2, state_hash = $3, snapshot_id = $4, last_full_sync_at = $5,
		last_seen_at = $5, behind_since = NULL, resync_requested_at = NULL, resync_reason = NULL, updated_at = $5
		WHERE agent_id = $1`, agent, gen, last.GetStateHash(), last.GetSnapshotId(), at)
	if err = sendBatch(ctx, tx, b); err != nil {
		return 0, err
	}
	return SnapshotApplied, nil
}

// Heartbeat records that the agent was seen and checks its state hash. When
// the verdict says Resync, the request is already recorded (rate limit):
// the caller sends the ResyncRequest.
func (o *Observed) Heartbeat(ctx context.Context, id *agentv1.Identity, mode agentv1.AgentMode, hb *agentv1.Heartbeat) (state.HeartbeatVerdict, error) {
	var v state.HeartbeatVerdict
	err := o.inTx(ctx, func(tx pgx.Tx) error {
		cur, _, err := lockAgent(ctx, tx, id, mode)
		if err != nil {
			return err
		}
		at := o.now()
		v = state.CheckHeartbeat(o.policy(), cur, hb, at)
		_, err = tx.Exec(ctx, `UPDATE agent_state SET last_seen_at = $2, behind_since = $3,
			resync_requested_at = CASE WHEN $4 THEN $2 ELSE resync_requested_at END,
			resync_reason = CASE WHEN $4 THEN $5 ELSE resync_reason END,
			updated_at = $2 WHERE agent_id = $1`,
			AgentKey(id), at, nullTime(v.BehindSince), v.Resync, v.Reason.String())
		if err != nil {
			return fmt.Errorf("recording heartbeat: %w", err)
		}
		return nil
	})
	return v, err
}

// RequestResync records that the hub is asking the agent for a snapshot
// (e.g. after a delta gap that didn't close). It returns false, recording
// nothing, if one was requested within the policy's interval.
func (o *Observed) RequestResync(ctx context.Context, id *agentv1.Identity, mode agentv1.AgentMode, reason agentv1.ResyncRequest_Reason) (bool, error) {
	ok := false
	err := o.inTx(ctx, func(tx pgx.Tx) error {
		cur, _, err := lockAgent(ctx, tx, id, mode)
		if err != nil {
			return err
		}
		at := o.now()
		if !cur.ResyncRequestedAt.IsZero() && at.Sub(cur.ResyncRequestedAt) < o.policy().MinResyncInterval {
			return nil
		}
		ok = true
		_, err = tx.Exec(ctx, `UPDATE agent_state SET resync_requested_at = $2, resync_reason = $3, updated_at = $2
			WHERE agent_id = $1`, AgentKey(id), at, reason.String())
		if err != nil {
			return fmt.Errorf("recording resync request: %w", err)
		}
		return nil
	})
	return ok, err
}

// Agent returns the stored summary for one agent, or ErrNotFound.
func (o *Observed) Agent(ctx context.Context, id *agentv1.Identity) (AgentState, error) {
	var (
		a                                   = AgentState{ID: id}
		mode                                string
		gen                                 *int64
		hash                                []byte
		snapshotID, reason                  *string
		lastSeen, lastSync, resyncRequested *time.Time
	)
	err := o.Pool.QueryRow(ctx, `SELECT mode, generation, state_hash, snapshot_id, last_seen_at, last_full_sync_at,
		resync_requested_at, resync_reason FROM agent_state WHERE agent_id = $1`, AgentKey(id)).
		Scan(&mode, &gen, &hash, &snapshotID, &lastSeen, &lastSync, &resyncRequested, &reason)
	if errors.Is(err, pgx.ErrNoRows) {
		return AgentState{}, ErrNotFound
	}
	if err != nil {
		return AgentState{}, fmt.Errorf("reading agent state: %w", err)
	}
	a.Mode = modeFromName(mode)
	if gen != nil {
		a.Known, a.Generation = true, uint64(*gen) //nolint:gosec // stored from uint64
		a.Hash, _ = protocol.ParseStateHash(hash)
	}
	if snapshotID != nil {
		a.SnapshotID = *snapshotID
	}
	if reason != nil {
		a.ResyncReason = *reason
	}
	a.LastSeen, a.LastFullSync, a.ResyncRequestedAt = timeOrZero(lastSeen), timeOrZero(lastSync), timeOrZero(resyncRequested)
	return a, nil
}

// Resources returns an agent's current resources.
func (o *Observed) Resources(ctx context.Context, id *agentv1.Identity) ([]*agentv1.Resource, error) {
	rows, err := o.Pool.Query(ctx, `SELECT layer, api_version, kind, namespace, name, resource_version, body
		FROM observed_resources WHERE agent_id = $1 ORDER BY layer, api_version, kind, namespace, name`, AgentKey(id))
	if err != nil {
		return nil, fmt.Errorf("reading resources: %w", err)
	}
	defer rows.Close()
	var out []*agentv1.Resource
	for rows.Next() {
		var (
			layer int16
			r     = &agentv1.Resource{Key: &agentv1.ResourceKey{}}
		)
		if err = rows.Scan(&layer, &r.Key.ApiVersion, &r.Key.Kind, &r.Key.Namespace, &r.Key.Name, &r.ResourceVersion, &r.Json); err != nil {
			return nil, fmt.Errorf("reading resources: %w", err)
		}
		r.Key.Layer = agentv1.Layer(layer)
		out = append(out, r)
	}
	return out, rows.Err()
}

// HistoryCount returns how many history entries an agent has (tests, metrics).
func (o *Observed) HistoryCount(ctx context.Context, id *agentv1.Identity) (int, error) {
	var n int
	err := o.Pool.QueryRow(ctx, `SELECT count(*) FROM observed_history WHERE agent_id = $1`, AgentKey(id)).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("counting history: %w", err)
	}
	return n, nil
}

// StaleAgents counts agents last seen before cutoff (or never).
func (o *Observed) StaleAgents(ctx context.Context, cutoff time.Time) (int, error) {
	var n int
	err := o.Pool.QueryRow(ctx, `SELECT count(*) FROM agent_state WHERE last_seen_at IS NULL OR last_seen_at < $1`, cutoff).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("counting stale agents: %w", err)
	}
	return n, nil
}

// SweepChunks deletes snapshot chunks older than cutoff (snapshots that
// never completed) and returns how many.
func (o *Observed) SweepChunks(ctx context.Context, cutoff time.Time) (int64, error) {
	tag, err := o.Pool.Exec(ctx, `DELETE FROM snapshot_chunks WHERE received_at < $1`, cutoff)
	if err != nil {
		return 0, fmt.Errorf("sweeping snapshot chunks: %w", err)
	}
	return tag.RowsAffected(), nil
}

var historyPartitionRE = regexp.MustCompile(`^observed_history_y(\d{4})m(\d{2})$`)

func monthStart(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

func historyPartition(month time.Time) string {
	return fmt.Sprintf("observed_history_y%04dm%02d", month.Year(), int(month.Month()))
}

// EnsureHistoryPartitions creates the monthly history partitions from the
// month containing now through monthsAhead more. Safe to call repeatedly.
func (o *Observed) EnsureHistoryPartitions(ctx context.Context, now time.Time, monthsAhead int) error {
	m := monthStart(now.UTC())
	for i := 0; i <= monthsAhead; i++ {
		from, to := m.AddDate(0, i, 0), m.AddDate(0, i+1, 0)
		// Names and bounds are generated here, never from input.
		sql := fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s PARTITION OF observed_history FOR VALUES FROM ('%s') TO ('%s')`,
			historyPartition(from), from.Format(time.RFC3339), to.Format(time.RFC3339))
		if _, err := o.Pool.Exec(ctx, sql); err != nil {
			return fmt.Errorf("creating history partition %s: %w", historyPartition(from), err)
		}
	}
	return nil
}

// DropHistoryBefore drops monthly history partitions that end on or before
// cutoff (retention) and returns their names.
func (o *Observed) DropHistoryBefore(ctx context.Context, cutoff time.Time) ([]string, error) {
	rows, err := o.Pool.Query(ctx, `SELECT c.relname FROM pg_inherits i
		JOIN pg_class c ON c.oid = i.inhrelid JOIN pg_class p ON p.oid = i.inhparent
		WHERE p.relname = 'observed_history' AND p.relnamespace = current_schema()::regnamespace`)
	if err != nil {
		return nil, fmt.Errorf("listing history partitions: %w", err)
	}
	var names []string
	for rows.Next() {
		var n string
		if err = rows.Scan(&n); err != nil {
			rows.Close()
			return nil, fmt.Errorf("listing history partitions: %w", err)
		}
		names = append(names, n)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return nil, err
	}
	var dropped []string
	for _, n := range names {
		m := historyPartitionRE.FindStringSubmatch(n)
		if m == nil {
			continue // the default partition
		}
		year, _ := strconv.Atoi(m[1])
		month, _ := strconv.Atoi(m[2])
		end := time.Date(year, time.Month(month), 1, 0, 0, 0, 0, time.UTC).AddDate(0, 1, 0)
		if end.After(cutoff) {
			continue
		}
		if _, err = o.Pool.Exec(ctx, "DROP TABLE "+pgx.Identifier{n}.Sanitize()); err != nil {
			return dropped, fmt.Errorf("dropping history partition %s: %w", n, err)
		}
		dropped = append(dropped, n)
	}
	return dropped, nil
}
