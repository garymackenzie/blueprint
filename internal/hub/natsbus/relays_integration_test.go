//go:build integration

package natsbus

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/relays"
)

func TestSiteRelaysAcrossReplicas(t *testing.T) {
	url := natsURL(t)
	ctx := context.Background()
	log := slog.New(slog.DiscardHandler)
	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix)
	ns := "rel-" + hex.EncodeToString(suffix)
	var stores []*SiteRelays
	for _, name := range []string{"a", "b"} {
		bus, err := Connect(ctx, url, name, log, Namespace(ns))
		if err != nil {
			t.Fatal(err)
		}
		defer bus.Close()
		s, err := bus.SiteRelays(ctx)
		if err != nil {
			t.Fatal(err)
		}
		stores = append(stores, s)
	}
	a, b := stores[0], stores[1]
	got, rev, err := a.Get(ctx, "retail", "lyon")
	if err != nil || rev != 0 || got.Epoch != 0 {
		t.Fatalf("empty: %+v %d %v", got, rev, err)
	}
	relay := &agentv1.Identity{Fleet: "retail", Site: "lyon", Cluster: "edge"}
	since := time.Now().UTC().Truncate(time.Millisecond)
	asg := relays.Assignment{Epoch: 7, Relay: relay, Mode: agentv1.AgentMode_AGENT_MODE_CLUSTER, Addresses: []string{"10.0.0.1:8444"}, Since: since}
	rev, err = a.CompareAndSet(ctx, "retail", "lyon", asg, 0)
	if err != nil || rev == 0 {
		t.Fatalf("create: %d %v", rev, err)
	}
	// The other replica sees it, and only one of two racing writers wins.
	got, brev, err := b.Get(ctx, "retail", "lyon")
	if err != nil || brev != rev || got.Epoch != 7 || !relays.Same(got.Relay, relay) || got.Addresses[0] != "10.0.0.1:8444" || !got.Since.Equal(since) {
		t.Fatalf("other replica: %+v %d %v", got, brev, err)
	}
	if _, err = a.CompareAndSet(ctx, "retail", "lyon", relays.Assignment{Epoch: 8}, rev); err != nil {
		t.Fatal(err)
	}
	if _, err = b.CompareAndSet(ctx, "retail", "lyon", relays.Assignment{Epoch: 9}, brev); !errors.Is(err, relays.ErrConflict) {
		t.Fatalf("stale write: %v", err)
	}
	if _, err = b.CompareAndSet(ctx, "retail", "lyon", relays.Assignment{Epoch: 9}, 0); !errors.Is(err, relays.ErrConflict) {
		t.Fatalf("second create: %v", err)
	}
	if got, _, _ = b.Get(ctx, "retail", "lyon"); got.Epoch != 8 || got.Relay != nil {
		t.Fatalf("after the race: %+v", got)
	}

	// Announcements reach every replica.
	heard := make(chan string, 2)
	for _, s := range stores {
		if err = s.OnAnnounce(func(_ context.Context, fleet, site string) { heard <- fleet + "/" + site }); err != nil {
			t.Fatal(err)
		}
		_ = s.nc.Flush()
	}
	if err = a.Announce("retail", "lyon"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		select {
		case h := <-heard:
			if h != "retail/lyon" {
				t.Fatalf("heard %q", h)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("announcement not heard on every replica")
		}
	}
}
