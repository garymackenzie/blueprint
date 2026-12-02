package app

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/garymackenzie/blueprint/internal/hub/inventory"
	"github.com/garymackenzie/blueprint/internal/hub/server"
	"github.com/garymackenzie/blueprint/internal/hub/store"
)

// inventoryReader adapts store.Inventory to server.InventoryReader,
// mapping the store's not-found to the server's. labelsChanged, when set,
// hears each fleet whose site labels changed (desired state is rendered
// again, #31).
type inventoryReader struct {
	*store.Inventory
	labelsChanged func(ctx context.Context, fleet string)
}

func (r inventoryReader) SetSiteLabels(ctx context.Context, fleet, site string, labels map[string]string) (map[string]string, error) {
	out, err := r.Inventory.SetSiteLabels(ctx, fleet, site, labels)
	if err == nil && r.labelsChanged != nil {
		r.labelsChanged(ctx, fleet)
	}
	return out, err
}

func notFound(err error) error {
	if errors.Is(err, store.ErrSiteNotFound) {
		return server.ErrNotFound
	}
	return err
}

func (r inventoryReader) Site(ctx context.Context, sc inventory.Scope, fleet, site string) (inventory.SiteDetail, error) {
	d, err := r.Inventory.Site(ctx, sc, fleet, site)
	return d, notFound(err)
}

func (r inventoryReader) Resources(ctx context.Context, sc inventory.Scope, fleet, site, cluster, node string, q inventory.ResourceQuery) ([]inventory.Resource, string, []inventory.Facet, error) {
	rs, next, f, err := r.Inventory.Resources(ctx, sc, fleet, site, cluster, node, q)
	return rs, next, f, notFound(err)
}

func (r inventoryReader) Resource(ctx context.Context, sc inventory.Scope, fleet, site, cluster, node string, layer int, apiVersion, kind, namespace, name string) (inventory.Resource, json.RawMessage, error) {
	m, b, err := r.Inventory.Resource(ctx, sc, fleet, site, cluster, node, layer, apiVersion, kind, namespace, name)
	return m, b, notFound(err)
}

// sessionSweepEvery is how often expired web UI sessions are deleted.
const sessionSweepEvery = time.Hour

// sweepSessions deletes expired web UI sessions every interval until ctx
// ends. Failures are logged and retried.
func sweepSessions(ctx context.Context, s *store.Sessions, every time.Duration, log *slog.Logger) error {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			if n, err := s.Sweep(ctx, time.Now()); err != nil {
				log.WarnContext(ctx, "sweeping expired sessions failed", "err", err)
			} else if n > 0 {
				log.DebugContext(ctx, "swept expired sessions", "count", n)
			}
		}
	}
}
