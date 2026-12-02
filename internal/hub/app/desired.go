package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/garymackenzie/blueprint/internal/hub/desiredstore"
	"github.com/garymackenzie/blueprint/internal/hub/gitsync"
	"github.com/garymackenzie/blueprint/internal/hub/natsbus"
	"github.com/garymackenzie/blueprint/internal/hub/server"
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

// newGitSync starts nothing: it builds the Git sync runner for the fleets
// in the configuration file, or returns nil when Git sync is off.
func newGitSync(path string, svc *desiredstore.Service, pool *pgxpool.Pool, reg prometheus.Registerer, log *slog.Logger) (*gitsync.Runner, error) {
	if path == "" {
		return nil, nil
	}
	cfg, err := gitsync.LoadConfig(path)
	if err != nil {
		return nil, err
	}
	states := &store.DesiredGitSync{Pool: pool}
	metrics := gitsync.NewMetrics(reg)
	var syncers []*gitsync.Syncer
	for _, fc := range cfg.Fleets {
		remote, err := gitsync.NewGoGit(fc)
		if err != nil {
			return nil, fmt.Errorf("fleet %s: %w", fc.Fleet, err)
		}
		syncers = append(syncers, &gitsync.Syncer{Cfg: fc, Remote: remote, Revisions: svc, States: states, Log: log, Metrics: metrics})
		log.Info("desired-state Git sync on", "fleet", fc.Fleet, "url", fc.URL, "branch", fc.Branch, "path", fc.Path, "direction", fc.Direction)
	}
	return gitsync.NewRunner(states, log, syncers...), nil
}

// gitAPI serves Git sync status and conflict resolution to the API.
type gitAPI struct {
	runner *gitsync.Runner
	states gitsync.States
}

// Status implements server.DesiredGit.
func (g gitAPI) Status(ctx context.Context, fleet string) (server.GitSyncView, error) {
	s := g.runner.Syncer(fleet)
	if s == nil {
		return server.GitSyncView{}, server.ErrNotConfigured
	}
	st, err := g.states.Get(ctx, fleet)
	if err != nil {
		return server.GitSyncView{}, err
	}
	c := s.Cfg
	return server.GitSyncView{URL: c.URL, Branch: c.Branch, Path: c.Path, Direction: c.Direction, Interval: c.Interval.String(), State: st}, nil
}

// Resolve implements server.DesiredGit.
func (g gitAPI) Resolve(ctx context.Context, fleet, winner string, by desiredstore.Author) (desiredstore.GitSync, error) {
	st, err := g.runner.Resolve(ctx, fleet, winner, by)
	switch {
	case errors.Is(err, gitsync.ErrNotConfigured):
		return st, server.ErrNotConfigured
	case errors.Is(err, gitsync.ErrNotConflict):
		return st, server.ErrNotConflict
	}
	return st, err
}

// Webhook implements server.DesiredGit.
func (g gitAPI) Webhook(fleet string, h http.Header, body []byte) error {
	err := g.runner.Webhook(fleet, h, body)
	switch {
	case errors.Is(err, gitsync.ErrNotConfigured):
		return server.ErrNotConfigured
	case errors.Is(err, gitsync.ErrBadSignature):
		return server.ErrBadSignature
	}
	return err
}
