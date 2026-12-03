package app

import (
	"context"
	"errors"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"

	"github.com/garymackenzie/blueprint/internal/hub/desiredstore"
	"github.com/garymackenzie/blueprint/internal/hub/natsbus"
	"github.com/garymackenzie/blueprint/internal/hub/render"
	"github.com/garymackenzie/blueprint/internal/hub/store"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

// headReader reads a fleet's parsed head revision: the desired-state
// service (#30).
type headReader interface {
	Head(ctx context.Context, fleet string) (desiredstore.Revision, error)
}

// headFleets lists the fleets that have a head revision.
type headFleets interface {
	HeadFleets(ctx context.Context) ([]string, error)
}

// revisionSource is what the render service reads desired state from.
type revisionSource interface {
	render.Revisions
	// Fleets are the fleets that have a head revision.
	Fleets(ctx context.Context) ([]string, error)
}

// headRevisions adapts the desired-state service to the render service.
type headRevisions struct {
	heads  headReader
	fleets headFleets
}

// Head implements render.Revisions. A fleet without a head is
// render.ErrNoRevision. A head that no longer parses
// (desiredstore.ErrUnreadable) stays an error: the render service logs it
// and keeps the fleet's last renders, and explain fails, rather than the
// fleet passing for one with no desired state.
func (h headRevisions) Head(ctx context.Context, fleet string) (render.Revision, error) {
	rev, err := h.heads.Head(ctx, fleet)
	if errors.Is(err, desiredstore.ErrNotFound) {
		return render.Revision{}, render.ErrNoRevision
	}
	if err != nil {
		return render.Revision{}, err
	}
	return render.Revision{ID: int64(rev.ID), Set: rev.Set}, nil
}

// Fleets implements revisionSource.
func (h headRevisions) Fleets(ctx context.Context) ([]string, error) {
	return h.fleets.HeadFleets(ctx)
}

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
// without NATS, by this hub's head and label changes (queued on triggers).
type desiredState struct {
	api       desiredAPI
	svc       *render.Service
	revisions revisionSource
	triggers  *renderTriggers
	bus       *natsbus.Bus
}

func newDesiredState(pool *pgxpool.Pool, revisions revisionSource, bus *natsbus.Bus, triggers *renderTriggers, log *slog.Logger) *desiredState {
	d := &desiredState{api: desiredAPI{renders: &store.Rendered{Pool: pool}}, revisions: revisions, triggers: triggers, bus: bus}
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

// run runs the render service until ctx ends, first rendering every fleet
// that has a head; without a service it returns at once.
func (d *desiredState) run(ctx context.Context) error {
	if d.svc == nil {
		return nil
	}
	if d.bus != nil {
		if err := d.bus.OnRenderTriggers(d.triggers.queue); err != nil {
			return err
		}
	}
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return d.svc.Run(gctx, d.triggers.ch) })
	g.Go(func() error { d.renderAtStart(gctx); return nil })
	if err := g.Wait(); !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

// renderAtStart queues a head render for every fleet with a head, so
// renders aren't stale after a restart. Unlike queue it waits for room
// rather than drop one: there may be more fleets than the queue holds.
func (d *desiredState) renderAtStart(ctx context.Context) {
	fleets, err := d.revisions.Fleets(ctx)
	if err != nil {
		d.triggers.log.ErrorContext(ctx, "listing fleets to render at start", "err", err)
		return
	}
	for _, fleet := range fleets {
		select {
		case d.triggers.ch <- render.Trigger{Fleet: fleet, Cause: render.CauseHead}:
		case <-ctx.Done():
			return
		}
	}
}
