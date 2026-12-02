package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/garymackenzie/blueprint/internal/hub/server"
	"github.com/garymackenzie/blueprint/internal/hub/store"
)

type memTrust struct {
	modes   map[string]string
	history []store.TrustChange
	err     error
}

func (m *memTrust) Get(_ context.Context, fleet string) (string, error) {
	if t, ok := m.modes[fleet]; ok {
		return t, m.err
	}
	return store.TrustBlind, m.err
}

func (m *memTrust) Set(_ context.Context, fleet, trust, by, _ string) error {
	if m.err != nil {
		return m.err
	}
	m.modes[fleet] = trust
	m.history = append([]store.TrustChange{{At: time.Now(), Fleet: fleet, Trust: trust, ChangedBy: by}}, m.history...)
	return nil
}

func (m *memTrust) List(context.Context, []string) ([]store.FleetTrust, error) {
	var out []store.FleetTrust
	for f, t := range m.modes {
		out = append(out, store.FleetTrust{Fleet: f, Trust: t})
	}
	return out, m.err
}

func (m *memTrust) History(context.Context, string, int) ([]store.TrustChange, error) {
	return m.history, m.err
}

func TestRelayTrustAPI(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	mem := &memTrust{modes: map[string]string{}}
	consistent := false
	var changed []string
	api := relayTrustAPI{store: mem, consistent: func() bool { return consistent }, changed: func(_ context.Context, f string) { changed = append(changed, f) }}

	if err := api.Set(ctx, "retail", "trusted", "ana", ""); !errors.Is(err, server.ErrTrustUnavailable) {
		t.Fatalf("trusted without consistent relays: %v", err)
	}
	if err := api.Set(ctx, "retail", "blind", "ana", ""); err != nil { // blind is always allowed
		t.Fatal(err)
	}
	consistent = true
	if err := api.Set(ctx, "retail", "trusted", "bo", ""); err != nil {
		t.Fatal(err)
	}
	v, err := api.Get(ctx, "retail")
	if err != nil || v.Trust != "trusted" || v.UpdatedBy != "bo" || len(v.History) != 2 {
		t.Fatalf("get %+v %v", v, err)
	}
	ls, err := api.List(ctx, nil)
	if err != nil || len(ls) != 1 || ls[0].Trust != "trusted" {
		t.Fatalf("list %+v %v", ls, err)
	}
	if len(changed) != 2 {
		t.Fatalf("changes applied %v", changed)
	}
	mem.err = errors.New("db down")
	if _, err = api.Get(ctx, "retail"); err == nil {
		t.Fatal("get with the store down")
	}
	if _, err = api.List(ctx, nil); err == nil {
		t.Fatal("list with the store down")
	}
	if err = api.Set(ctx, "retail", "blind", "ana", ""); err == nil || len(changed) != 2 {
		t.Fatal("set with the store down")
	}
}
