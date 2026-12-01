package app

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/garymackenzie/blueprint/internal/hub/inventory"
	"github.com/garymackenzie/blueprint/internal/hub/server"
	"github.com/garymackenzie/blueprint/internal/hub/store"
)

// inventoryReader adapts store.Inventory to server.InventoryReader,
// mapping the store's not-found to the server's.
type inventoryReader struct{ *store.Inventory }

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
