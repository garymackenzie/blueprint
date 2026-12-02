package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Relay trust modes (ADR-0019).
const (
	TrustBlind   = "blind"
	TrustTrusted = "trusted"
)

// FleetTrust is a fleet's site relay trust mode.
type FleetTrust struct {
	Fleet     string
	Trust     string // TrustBlind or TrustTrusted
	UpdatedBy string
	UpdatedAt time.Time
}

// TrustChange is one recorded change.
type TrustChange struct {
	At        time.Time
	Fleet     string
	Trust     string
	ChangedBy string
	TokenID   string
}

// RelayTrust keeps each fleet's relay trust mode and its history.
type RelayTrust struct{ Pool *pgxpool.Pool }

// Get returns fleet's trust mode: TrustBlind unless set to trusted.
func (s *RelayTrust) Get(ctx context.Context, fleet string) (string, error) {
	var trust string
	err := s.Pool.QueryRow(ctx, `SELECT trust FROM relay_trust WHERE fleet = $1`, fleet).Scan(&trust)
	if errors.Is(err, pgx.ErrNoRows) {
		return TrustBlind, nil
	}
	if err != nil {
		return "", fmt.Errorf("reading relay trust: %w", err)
	}
	return trust, nil
}

// Set stores fleet's trust mode and records the change, in one transaction.
func (s *RelayTrust) Set(ctx context.Context, fleet, trust, by, tokenID string) error {
	if trust != TrustBlind && trust != TrustTrusted {
		return fmt.Errorf("relay trust must be %s or %s, got %q", TrustBlind, TrustTrusted, trust)
	}
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO relay_trust (fleet, trust, updated_by) VALUES ($1, $2, $3)
			ON CONFLICT (fleet) DO UPDATE SET trust = EXCLUDED.trust, updated_by = EXCLUDED.updated_by, updated_at = now()`,
			fleet, trust, by); err != nil {
			return fmt.Errorf("setting relay trust: %w", err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO relay_trust_changes (fleet, trust, changed_by, token_id) VALUES ($1, $2, $3, NULLIF($4, ''))`,
			fleet, trust, by, tokenID); err != nil {
			return fmt.Errorf("recording the relay trust change: %w", err)
		}
		return nil
	})
}

// List returns the fleets with a stored mode among fleets (nil: all).
func (s *RelayTrust) List(ctx context.Context, fleets []string) ([]FleetTrust, error) {
	rows, err := s.Pool.Query(ctx, `SELECT fleet, trust, updated_by, updated_at FROM relay_trust
		WHERE $1::text[] IS NULL OR fleet = ANY($1) ORDER BY fleet`, fleets)
	if err != nil {
		return nil, fmt.Errorf("listing relay trust: %w", err)
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (FleetTrust, error) {
		var t FleetTrust
		return t, r.Scan(&t.Fleet, &t.Trust, &t.UpdatedBy, &t.UpdatedAt)
	})
}

// History returns fleet's recorded changes, newest first.
func (s *RelayTrust) History(ctx context.Context, fleet string, limit int) ([]TrustChange, error) {
	rows, err := s.Pool.Query(ctx, `SELECT at, fleet, trust, changed_by, COALESCE(token_id, '') FROM relay_trust_changes
		WHERE fleet = $1 ORDER BY id DESC LIMIT $2`, fleet, limit)
	if err != nil {
		return nil, fmt.Errorf("reading relay trust history: %w", err)
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (TrustChange, error) {
		var c TrustChange
		return c, r.Scan(&c.At, &c.Fleet, &c.Trust, &c.ChangedBy, &c.TokenID)
	})
}
