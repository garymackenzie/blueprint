package app

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/garymackenzie/blueprint/internal/hub/desiredstore"
	"github.com/garymackenzie/blueprint/internal/hub/natsbus"
	"github.com/garymackenzie/blueprint/internal/hub/store"
)

// desiredHeads announces desired-state head changes to every replica
// through NATS (ADR-0023). Without NATS nothing in this replica listens
// yet; consumers also read the head themselves.
type desiredHeads struct {
	publish func(fleet string, payload []byte) error // nil without NATS
	log     *slog.Logger
}

// HeadChanged implements desiredstore.Publisher.
func (d desiredHeads) HeadChanged(ctx context.Context, e desiredstore.HeadChanged) {
	if d.publish == nil {
		return
	}
	payload, _ := json.Marshal(e) // plain data: can't fail
	if err := d.publish(e.Fleet, payload); err != nil {
		d.log.WarnContext(ctx, "announcing a desired-state head change", "fleet", e.Fleet, "revision", e.Revision, "err", err)
	}
}

// newDesired builds the desired-state service on Postgres.
func newDesired(pool *pgxpool.Pool, bus *natsbus.Bus, log *slog.Logger) *desiredstore.Service {
	heads := desiredHeads{log: log}
	if bus != nil {
		heads.publish = bus.PublishDesiredHead
	}
	return &desiredstore.Service{
		Repo:    &store.DesiredRevisions{Pool: pool},
		Targets: &store.DesiredTargets{Pool: pool},
		Events:  heads,
		Logger:  log,
	}
}
