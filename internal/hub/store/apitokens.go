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

// APITokens stores operator API tokens (ADR-0014).
type APITokens struct {
	Pool *pgxpool.Pool
}

//nolint:gosec // column names, not a credential
const apiTokenColumns = `id, name, role, fleets, secret_hash, created_by, created_at, expires_at, last_used_at, revoked_at`

func scanAPIToken(row pgx.Row) (rbac.Token, error) {
	var (
		t                      rbac.Token
		role                   string
		expires, used, revoked *time.Time
	)
	if err := row.Scan(&t.ID, &t.Name, &role, &t.Grant.Fleets, &t.SecretHash, &t.CreatedBy, &t.CreatedAt, &expires, &used, &revoked); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return t, rbac.ErrTokenNotFound
		}
		return t, fmt.Errorf("reading API token: %w", err)
	}
	r, err := rbac.ParseRole(role)
	if err != nil {
		return t, err
	}
	t.Grant.Role = r
	t.ExpiresAt, t.LastUsedAt, t.RevokedAt = timeOrZero(expires), timeOrZero(used), timeOrZero(revoked)
	return t, nil
}

// Create stores a new token.
func (s *APITokens) Create(ctx context.Context, t rbac.Token) error {
	fleets := t.Grant.Fleets
	if fleets == nil {
		fleets = []string{}
	}
	_, err := s.Pool.Exec(ctx, `INSERT INTO api_tokens (id, name, role, fleets, secret_hash, created_by, created_at, expires_at)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
		t.ID, t.Name, t.Grant.Role.String(), fleets, t.SecretHash, t.CreatedBy, t.CreatedAt, nullTime(t.ExpiresAt))
	if err != nil {
		return fmt.Errorf("creating API token: %w", err)
	}
	return nil
}

// Get returns a token by ID.
func (s *APITokens) Get(ctx context.Context, id string) (rbac.Token, error) {
	return scanAPIToken(s.Pool.QueryRow(ctx, `SELECT `+apiTokenColumns+` FROM api_tokens WHERE id = $1`, id))
}

// List returns every token, newest first.
func (s *APITokens) List(ctx context.Context) ([]rbac.Token, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+apiTokenColumns+` FROM api_tokens ORDER BY created_at DESC, id`)
	if err != nil {
		return nil, fmt.Errorf("listing API tokens: %w", err)
	}
	defer rows.Close()
	var out []rbac.Token
	for rows.Next() {
		t, err := scanAPIToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing API tokens: %w", err)
	}
	return out, nil
}

// Revoke revokes an active token.
func (s *APITokens) Revoke(ctx context.Context, id string, at time.Time) error {
	tag, err := s.Pool.Exec(ctx, `UPDATE api_tokens SET revoked_at = $2 WHERE id = $1 AND revoked_at IS NULL`, id, at)
	if err != nil {
		return fmt.Errorf("revoking API token: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return rbac.ErrTokenNotFound
	}
	return nil
}

// Touch records that a token was used, at most once a minute (no write per
// request).
func (s *APITokens) Touch(ctx context.Context, id string, at time.Time) error {
	_, err := s.Pool.Exec(ctx, `UPDATE api_tokens SET last_used_at = $2::timestamptz
		WHERE id = $1 AND (last_used_at IS NULL OR last_used_at < $2::timestamptz - interval '1 minute')`, id, at)
	if err != nil {
		return fmt.Errorf("recording API token use: %w", err)
	}
	return nil
}
