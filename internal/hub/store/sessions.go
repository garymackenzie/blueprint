package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/garymackenzie/blueprint/internal/hub/rbac"
)

// Sessions stores web UI sessions by the hash of their cookie.
type Sessions struct {
	Pool *pgxpool.Pool
}

// Create stores a session.
func (s *Sessions) Create(ctx context.Context, idHash []byte, sess rbac.Session, now time.Time) error {
	fleets := sess.Grant.Fleets
	if fleets == nil {
		fleets = []string{}
	}
	_, err := s.Pool.Exec(ctx, `INSERT INTO ui_sessions (id_hash, token_id, name, role, fleets, created_at, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, idHash, nullIfEmpty(sess.TokenID), sess.Name, sess.Grant.Role.String(), fleets, now, sess.ExpiresAt)
	if err != nil {
		return fmt.Errorf("creating session: %w", err)
	}
	return nil
}

// Get returns a live session: unexpired, and, if made with an API token,
// that token still usable (revoking a token ends its sessions at once).
func (s *Sessions) Get(ctx context.Context, idHash []byte, now time.Time) (rbac.Session, error) {
	var (
		sess    rbac.Session
		tokenID *string
		role    string
	)
	err := s.Pool.QueryRow(ctx, `
SELECT s.token_id, s.name, s.role, s.fleets, s.expires_at FROM ui_sessions s
  LEFT JOIN api_tokens t ON t.id = s.token_id
 WHERE s.id_hash = $1 AND s.expires_at > $2
   AND (s.token_id IS NULL OR (t.revoked_at IS NULL AND (t.expires_at IS NULL OR t.expires_at > $2)))`, idHash, now).
		Scan(&tokenID, &sess.Name, &role, &sess.Grant.Fleets, &sess.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return sess, rbac.ErrSessionNotFound
	}
	if err != nil {
		return sess, fmt.Errorf("reading session: %w", err)
	}
	if tokenID != nil {
		sess.TokenID = *tokenID
	}
	if sess.Grant.Role, err = rbac.ParseRole(role); err != nil {
		return sess, err
	}
	return sess, nil
}

// Delete ends a session.
func (s *Sessions) Delete(ctx context.Context, idHash []byte) error {
	if _, err := s.Pool.Exec(ctx, `DELETE FROM ui_sessions WHERE id_hash = $1`, idHash); err != nil {
		return fmt.Errorf("deleting session: %w", err)
	}
	return nil
}

// Sweep deletes expired sessions.
func (s *Sessions) Sweep(ctx context.Context, now time.Time) (int64, error) {
	tag, err := s.Pool.Exec(ctx, `DELETE FROM ui_sessions WHERE expires_at <= $1`, now)
	if err != nil {
		return 0, fmt.Errorf("sweeping sessions: %w", err)
	}
	return tag.RowsAffected(), nil
}
