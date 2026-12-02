package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/garymackenzie/blueprint/internal/hub/desiredstore"
)

// DesiredGitSync keeps each fleet's Git sync state (ADR-0023) and the lock
// that lets one replica at a time sync a fleet.
type DesiredGitSync struct {
	Pool *pgxpool.Pool
}

// Get returns the fleet's state; a fleet never synced is state ok with no
// pointers.
func (s *DesiredGitSync) Get(ctx context.Context, fleet string) (desiredstore.GitSync, error) {
	st := desiredstore.GitSync{Fleet: fleet, State: desiredstore.SyncOK}
	var rev int64
	var detail []byte
	err := s.Pool.QueryRow(ctx, `SELECT COALESCE(last_commit, ''), COALESCE(last_revision, 0), state, detail, updated_at
		FROM desired_git_sync WHERE fleet = $1`, fleet).Scan(&st.LastCommit, &rev, &st.State, &detail, &st.Updated)
	if errors.Is(err, pgx.ErrNoRows) {
		return st, nil
	}
	if err != nil {
		return st, fmt.Errorf("reading Git sync state: %w", err)
	}
	st.LastRevision = desiredstore.ID(rev)
	if err = json.Unmarshal(detail, &st.Detail); err != nil {
		return st, fmt.Errorf("reading Git sync detail: %w", err)
	}
	return st, nil
}

// Put stores the fleet's state.
func (s *DesiredGitSync) Put(ctx context.Context, st desiredstore.GitSync) error {
	detail, err := json.Marshal(st.Detail)
	if err != nil {
		return fmt.Errorf("encoding Git sync detail: %w", err)
	}
	_, err = s.Pool.Exec(ctx, `INSERT INTO desired_git_sync (fleet, last_commit, last_revision, state, detail, updated_at)
		VALUES ($1, $2, $3, $4, $5, now())
		ON CONFLICT (fleet) DO UPDATE SET last_commit = EXCLUDED.last_commit, last_revision = EXCLUDED.last_revision,
			state = EXCLUDED.state, detail = EXCLUDED.detail, updated_at = now()`,
		st.Fleet, nullIfEmpty(st.LastCommit), nullID(st.LastRevision), st.State, detail)
	if err != nil {
		return fmt.Errorf("storing Git sync state: %w", err)
	}
	return nil
}

// Lock takes the fleet's sync lock if no other replica holds it. The
// lock is held on its own connection until unlock is called (or the
// connection dies).
func (s *DesiredGitSync) Lock(ctx context.Context, fleet string) (unlock func(), ok bool, err error) {
	conn, err := s.Pool.Acquire(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("taking the Git sync lock: %w", err)
	}
	key := "bp:desired-git:" + fleet
	if err = conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended($1, 0))`, key).Scan(&ok); err != nil || !ok {
		conn.Release()
		if err != nil {
			return nil, false, fmt.Errorf("taking the Git sync lock: %w", err)
		}
		return nil, false, nil
	}
	return func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, key)
		conn.Release()
	}, true, nil
}
