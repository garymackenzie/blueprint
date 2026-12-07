package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/sync/errgroup"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/config"
	"github.com/garymackenzie/blueprint/internal/hub/drift"
	"github.com/garymackenzie/blueprint/internal/hub/invariants"
	"github.com/garymackenzie/blueprint/internal/hub/natsbus"
	"github.com/garymackenzie/blueprint/internal/hub/render"
	"github.com/garymackenzie/blueprint/internal/hub/server"
	"github.com/garymackenzie/blueprint/internal/hub/store"
)

// Drift timing (ADR-0026).
const (
	// driftCoalesce collects triggers before queueing them, so a burst of
	// deltas from one cluster becomes one request.
	driftCoalesce = time.Second
	// driftSweepEvery is how often the sweep queues targets with no recent
	// check; it also runs once at start.
	driftSweepEvery = 10 * time.Minute
)

// driftSweepStore is what the sweep and housekeeping need of the reports.
type driftSweepStore interface {
	LockSweep(ctx context.Context) (unlock func(), ok bool, err error)
	DeleteGone(ctx context.Context) (int64, error)
	Due(ctx context.Context, engine int, checkedBefore time.Time) ([]render.TargetID, error)
	EnsureHistoryPartitions(ctx context.Context, now time.Time, monthsAhead int) error
	DropHistoryBefore(ctx context.Context, cutoff time.Time) ([]string, error)
}

// driftEngine wires drift detection into the hub (#33, ADR-0026): triggers
// (agent state applied, renders changed, the sweep) are collected for a
// second, then queued on NATS's DRIFT_WORK stream, which every replica's
// workers share, or without NATS on an in-process queue.
type driftEngine struct {
	svc     *drift.Service
	store   driftSweepStore
	bus     *natsbus.Bus // nil without NATS
	queue   *drift.Queue // used without NATS
	metrics *drift.Metrics
	workers int
	locks   *pgxpool.Pool // holds per-target drift locks; see store.DriftInputs.Locks
	history int           // months kept
	log     *slog.Logger
	now     func() time.Time

	mu      sync.Mutex
	pending map[render.TargetID]struct{}
}

func newDrift(ctx context.Context, cfg config.Drift, pool *pgxpool.Pool, observed *store.Observed, staleAfter time.Duration, bus *natsbus.Bus, reg prometheus.Registerer, log *slog.Logger) (*driftEngine, error) {
	// The per-target locks get their own pool, one connection per worker
	// plus one, so a worker holding a lock never waits on the main pool for
	// a connection another lock holder has (store.DriftInputs.Locks).
	lockCfg := pool.Config().Copy()
	lockCfg.MaxConns = int32(max(cfg.Workers, 1)) + 1 //nolint:gosec // workers is validated small
	lockCfg.MinConns = 0
	locks, err := pgxpool.NewWithConfig(ctx, lockCfg)
	if err != nil {
		return nil, fmt.Errorf("opening the drift lock pool: %w", err)
	}
	reports := &store.DriftReports{Pool: pool}
	inputs := &store.DriftInputs{Observed: observed, StaleAfter: staleAfter, Locks: locks}
	d := &driftEngine{
		store: reports, bus: bus, queue: drift.NewQueue(), metrics: drift.NewMetrics(reg),
		workers: cfg.Workers, locks: locks, history: cfg.HistoryMonths, log: log, now: time.Now,
		pending: map[render.TargetID]struct{}{},
	}
	d.queue.Metrics = d.metrics
	var pub drift.Publisher = logDriftPublisher{log: log}
	if bus != nil {
		pub = bus
	}
	d.svc = &drift.Service{
		Inputs: inputs, Reports: reports, Locker: inputs, Publisher: pub, Library: invariants.Builtin(),
		Log: log, Metrics: d.metrics, MinInterval: cfg.MinInterval,
	}
	return d, nil
}

// close releases the lock pool once run has returned; nil does nothing.
func (d *driftEngine) close() {
	if d != nil {
		d.locks.Close()
	}
}

// wireDrift builds drift detection where the gateway ingests agent state,
// hooked to ingest and, without NATS, to the render service; nil without
// a gateway.
func wireDrift(ctx context.Context, cfg config.Drift, pool *pgxpool.Pool, tunnel *tunnelServer, renders *desiredState, reg prometheus.Registerer, log *slog.Logger) (*driftEngine, error) {
	if tunnel == nil {
		return nil, nil
	}
	d, err := newDrift(ctx, cfg, pool, tunnel.observed, tunnel.stale, tunnel.bus, reg, log)
	if err != nil {
		return nil, err
	}
	tunnel.ingest.Changed = d.agentChanged
	if tunnel.bus == nil && renders.svc != nil {
		renders.svc.Publisher = renderedToDrift{next: renders.svc.Publisher, mark: d.mark}
	}
	return d, nil
}

// mark asks for id to be checked; queued within driftCoalesce. It never
// blocks, so NATS handlers and ingest may call it.
func (d *driftEngine) mark(id render.TargetID) {
	d.mu.Lock()
	d.pending[id] = struct{}{}
	d.mu.Unlock()
}

// agentChanged is ingest's Changed hook: the agent's target needs a check.
func (d *driftEngine) agentChanged(_ context.Context, id *agentv1.Identity) {
	d.mark(render.TargetID{Fleet: id.GetFleet(), Site: id.GetSite(), Cluster: id.GetCluster()})
}

// flush queues the marked targets.
func (d *driftEngine) flush(ctx context.Context) {
	d.mu.Lock()
	ids := d.pending
	d.pending = map[render.TargetID]struct{}{}
	d.mu.Unlock()
	for id := range ids {
		d.enqueue(ctx, id)
	}
}

func (d *driftEngine) enqueue(ctx context.Context, id render.TargetID) {
	if d.bus == nil {
		d.queue.Enqueue(id)
		return
	}
	if err := d.bus.EnqueueDrift(ctx, id); err != nil {
		// The sweep finds it within driftSweepEvery.
		d.log.WarnContext(ctx, "queueing a drift check failed", "fleet", id.Fleet, "site", id.Site, "cluster", id.Cluster, "err", err)
	}
}

// sweep queues every target due a check, on the one replica holding the
// sweep lock, and deletes reports of targets no longer rendered.
func (d *driftEngine) sweep(ctx context.Context) {
	unlock, ok, err := d.store.LockSweep(ctx)
	if err != nil || !ok {
		if err != nil {
			d.log.WarnContext(ctx, "drift sweep: taking its lock failed", "err", err)
		}
		return
	}
	defer unlock()
	if n, delErr := d.store.DeleteGone(ctx); delErr != nil {
		d.log.WarnContext(ctx, "drift sweep: deleting old reports failed", "err", delErr)
	} else if n > 0 {
		d.log.InfoContext(ctx, "drift sweep: deleted reports of targets no longer rendered", "reports", n)
	}
	due, err := d.store.Due(ctx, drift.EngineVersion, d.now().Add(-driftSweepEvery))
	if err != nil {
		d.log.WarnContext(ctx, "drift sweep: listing targets failed", "err", err)
		return
	}
	for _, id := range due {
		if ctx.Err() != nil {
			return
		}
		d.enqueue(ctx, id)
	}
	d.log.DebugContext(ctx, "drift sweep queued targets", "targets", len(due))
}

// housekeeping creates drift history partitions ahead of time and drops
// those older than the retention (BP_DRIFT_HISTORY_MONTHS).
func (d *driftEngine) housekeeping(ctx context.Context) {
	now := d.now()
	if err := d.store.EnsureHistoryPartitions(ctx, now, 2); err != nil {
		d.log.WarnContext(ctx, "creating drift history partitions failed", "err", err)
	}
	if dropped, err := d.store.DropHistoryBefore(ctx, now.AddDate(0, -d.history, 0)); err != nil {
		d.log.WarnContext(ctx, "drift history retention failed", "err", err)
	} else if len(dropped) > 0 {
		d.log.InfoContext(ctx, "dropped old drift history", "partitions", dropped)
	}
}

// run checks targets until ctx ends.
func (d *driftEngine) run(ctx context.Context) error {
	var src drift.Source = d.queue
	if d.bus != nil {
		var err error
		if src, err = d.bus.DriftSource(ctx); err != nil {
			return err
		}
		if err = d.bus.OnRendered(func(_ context.Context, id render.TargetID) { d.mark(id) }); err != nil {
			return err
		}
	}
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return d.svc.Run(gctx, src, d.workers) })
	g.Go(func() error { d.loop(gctx); return nil })
	if err := g.Wait(); err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

// loop flushes triggers every driftCoalesce, sweeps every driftSweepEvery
// and keeps the history partitions daily, starting with a sweep.
func (d *driftEngine) loop(ctx context.Context) {
	d.housekeeping(ctx)
	d.sweep(ctx)
	tick := time.NewTicker(driftCoalesce)
	defer tick.Stop()
	perSweep := int(driftSweepEvery / driftCoalesce)
	perDay := int(24 * time.Hour / driftCoalesce)
	for n := 1; ; n++ {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		d.flush(ctx)
		if d.bus != nil && n%60 == 0 {
			if p, err := d.bus.DriftPending(ctx); err == nil {
				d.metrics.Pending.Set(float64(p))
			}
		}
		if n%perSweep == 0 {
			d.sweep(ctx)
		}
		if n%perDay == 0 {
			d.housekeeping(ctx)
		}
	}
}

// driftAPI serves stored drift reports to the API.
type driftAPI struct{ reports *store.DriftReports }

func (a driftAPI) List(ctx context.Context, fleet string, f drift.Filter, after string, limit int) ([]drift.Summary, string, error) {
	out, next, err := a.reports.List(ctx, fleet, f, after, limit)
	if errors.Is(err, store.ErrBadCursor) {
		return nil, "", server.ErrBadCursor
	}
	return out, next, err
}

func (a driftAPI) Get(ctx context.Context, id render.TargetID) (drift.Stored, error) {
	return a.reports.Get(ctx, id)
}

func (a driftAPI) History(ctx context.Context, id render.TargetID, before time.Time, limit int) ([]drift.HistoryEntry, error) {
	return a.reports.History(ctx, id, before, limit)
}

func (a driftAPI) HistoryReport(ctx context.Context, id render.TargetID, digest string) (drift.Stored, error) {
	return a.reports.HistoryReport(ctx, id, digest)
}

func (a driftAPI) Heatmap(ctx context.Context, fleet string, f drift.Filter, by drift.HeatmapBy, label string) (drift.Heatmap, error) {
	return a.reports.Heatmap(ctx, fleet, f, by, label)
}

func (a driftAPI) Facets(ctx context.Context, fleet string, f drift.Filter) (drift.Facets, error) {
	return a.reports.Facets(ctx, fleet, f)
}

func (a driftAPI) FleetTotals(ctx context.Context, fleets []string) ([]drift.FleetTotals, error) {
	return a.reports.FleetTotals(ctx, fleets)
}

func (a driftAPI) Freshness(ctx context.Context, fleet string) (int, time.Time, error) {
	return a.reports.Freshness(ctx, fleet)
}

// logDriftPublisher stands in for NATS on a single hub: report changes are
// only logged.
type logDriftPublisher struct{ log *slog.Logger }

func (p logDriftPublisher) DriftChanged(ctx context.Context, id render.TargetID, digest string, _ []drift.LayerSummary) error {
	p.log.DebugContext(ctx, "drift report changed", "fleet", id.Fleet, "site", id.Site, "cluster", id.Cluster, "digest", digest)
	return nil
}

// renderedToDrift passes a single hub's render changes on to drift
// detection; with NATS they arrive on bp.render.> instead.
type renderedToDrift struct {
	next render.Publisher
	mark func(render.TargetID)
}

func (r renderedToDrift) Rendered(ctx context.Context, changed []render.Result) error {
	for _, res := range changed {
		r.mark(res.ID)
	}
	return r.next.Rendered(ctx, changed)
}
