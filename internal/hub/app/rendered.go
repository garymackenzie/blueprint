package app

import (
	"context"
	"errors"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/garymackenzie/blueprint/internal/hub/natsbus"
	"github.com/garymackenzie/blueprint/internal/hub/render"
	"github.com/garymackenzie/blueprint/internal/hub/store"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// desiredAPI serves rendered desired state (#31) to the API: renders from
// Postgres, and explain from the render service once there is one.
type desiredAPI struct {
	renders *store.Rendered
	svc     *render.Service // nil until a desired-state store is wired
}

func (d desiredAPI) Rendered(ctx context.Context, id render.TargetID) (render.Stored, error) {
	return d.renders.Get(ctx, id)
}

func (d desiredAPI) Explain(ctx context.Context, id render.TargetID, p desired.Path) ([]desired.TraceStep, error) {
	if d.svc == nil {
		return nil, render.ErrNoRevision
	}
	return d.svc.Explain(ctx, id, p)
}

// logPublisher stands in for NATS on a single hub without it: render
// changes are only logged.
type logPublisher struct{ log *slog.Logger }

func (p logPublisher) Rendered(ctx context.Context, changed []render.Result) error {
	p.log.DebugContext(ctx, "renders changed", "targets", len(changed))
	return nil
}

// renderTriggers queues reasons to render a fleet again for the render
// service, which is the queue's only reader. Queueing never blocks: when the
// queue is full a trigger is dropped, since a queued one renders the same
// fleet or a later one will.
type renderTriggers struct {
	ch  chan render.Trigger
	log *slog.Logger
}

func newRenderTriggers(log *slog.Logger) *renderTriggers {
	return &renderTriggers{ch: make(chan render.Trigger, 256), log: log}
}

func (r *renderTriggers) queue(ctx context.Context, t render.Trigger) {
	select {
	case r.ch <- t:
	default:
		r.log.WarnContext(ctx, "render trigger queue full; dropping one", "fleet", t.Fleet)
	}
}

// desiredState wires rendering into the hub (#31, ADR-0024). The API
// serves stored renders; with a revision source (#30) the render service
// also runs, fed by NATS (any replica's head, label and connect events) or,
// without NATS, by this hub's label changes.
type desiredState struct {
	api      desiredAPI
	svc      *render.Service
	triggers *renderTriggers
	bus      *natsbus.Bus
}

func newDesiredState(pool *pgxpool.Pool, revisions render.Revisions, bus *natsbus.Bus, log *slog.Logger) *desiredState {
	d := &desiredState{api: desiredAPI{renders: &store.Rendered{Pool: pool}}, triggers: newRenderTriggers(log), bus: bus}
	if revisions == nil {
		return d
	}
	var pub render.Publisher = logPublisher{log: log}
	if bus != nil {
		pub = bus
	}
	d.svc = &render.Service{
		Revisions: revisions, Targets: &store.RenderTargets{Pool: pool}, Store: d.api.renders, Publisher: pub, Log: log,
	}
	d.api.svc = d.svc
	return d
}

// labelsChanged asks for fleet to be rendered again after a label change.
func (d *desiredState) labelsChanged(ctx context.Context, fleet string) {
	switch {
	case d.bus == nil && d.svc == nil:
		return // nothing renders on this hub
	case d.bus != nil: // every replica hears it
		if err := d.bus.PublishInventoryChanged(fleet); err != nil {
			d.triggers.log.WarnContext(ctx, "announcing a label change", "fleet", fleet, "err", err)
		}
	default:
		d.triggers.queue(ctx, render.Trigger{Fleet: fleet, Cause: render.CauseInventory})
	}
}

// run runs the render service until ctx ends; without one it returns at
// once.
func (d *desiredState) run(ctx context.Context) error {
	if d.svc == nil {
		return nil
	}
	if d.bus != nil {
		if err := d.bus.OnRenderTriggers(d.triggers.queue); err != nil {
			return err
		}
	}
	if err := d.svc.Run(ctx, d.triggers.ch); !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}
