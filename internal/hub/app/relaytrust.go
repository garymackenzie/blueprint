package app

import (
	"context"

	"github.com/garymackenzie/blueprint/internal/hub/server"
	"github.com/garymackenzie/blueprint/internal/hub/store"
)

// trustStore is what the relay trust API needs (store.RelayTrust).
type trustStore interface {
	Get(ctx context.Context, fleet string) (string, error)
	Set(ctx context.Context, fleet, trust, by, tokenID string) error
	List(ctx context.Context, fleets []string) ([]store.FleetTrust, error)
	History(ctx context.Context, fleet string, limit int) ([]store.TrustChange, error)
}

// trustHistory is how many changes the API shows per fleet.
const trustHistory = 20

// relayTrustAPI serves the relay trust API (server.RelayTrustStore).
type relayTrustAPI struct {
	store trustStore
	// consistent reports whether every hub replica decides site relays
	// from one store (one replica, or NATS): trusted mode relies on it.
	consistent func() bool
	// changed applies a fleet's new mode to its sites (nil: nothing yet).
	changed func(ctx context.Context, fleet string)
}

// List implements server.RelayTrustStore.
func (a relayTrustAPI) List(ctx context.Context, fleets []string) ([]server.RelayTrustView, error) {
	ts, err := a.store.List(ctx, fleets)
	if err != nil {
		return nil, err
	}
	out := make([]server.RelayTrustView, 0, len(ts))
	for _, t := range ts {
		out = append(out, server.RelayTrustView{Fleet: t.Fleet, Trust: t.Trust, UpdatedBy: t.UpdatedBy, UpdatedAt: t.UpdatedAt})
	}
	return out, nil
}

// Get implements server.RelayTrustStore.
func (a relayTrustAPI) Get(ctx context.Context, fleet string) (server.RelayTrustView, error) {
	trust, err := a.store.Get(ctx, fleet)
	if err != nil {
		return server.RelayTrustView{}, err
	}
	hist, err := a.store.History(ctx, fleet, trustHistory)
	if err != nil {
		return server.RelayTrustView{}, err
	}
	v := server.RelayTrustView{Fleet: fleet, Trust: trust}
	for i, c := range hist {
		if i == 0 {
			v.UpdatedBy, v.UpdatedAt = c.ChangedBy, c.At
		}
		v.History = append(v.History, server.TrustChangeView{At: c.At, Trust: c.Trust, ChangedBy: c.ChangedBy})
	}
	return v, nil
}

// Set implements server.RelayTrustStore.
func (a relayTrustAPI) Set(ctx context.Context, fleet, trust, by, tokenID string) error {
	if trust == store.TrustTrusted && a.consistent != nil && !a.consistent() {
		return server.ErrTrustUnavailable
	}
	if err := a.store.Set(ctx, fleet, trust, by, tokenID); err != nil {
		return err
	}
	if a.changed != nil {
		a.changed(context.WithoutCancel(ctx), fleet)
	}
	return nil
}
