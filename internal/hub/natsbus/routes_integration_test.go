//go:build integration

package natsbus

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/gateway"
)

// routeBuses connects n replicas sharing a namespace of their own (the TTL
// is a bucket setting, so tests never touch the default bucket's) and
// removes the bucket afterwards.
func routeBuses(t *testing.T, ttl time.Duration, replicas ...string) []*Bus {
	t.Helper()
	url := natsURL(t)
	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix)
	ns := "rt-" + hex.EncodeToString(suffix)
	log := slog.New(slog.DiscardHandler)
	var buses []*Bus
	for _, r := range replicas {
		b, err := Connect(t.Context(), url, r, log, Namespace(ns), RouteTTL(ttl))
		if err != nil {
			t.Fatal(err)
		}
		if err = b.Attach(&fakeGateway{}); err != nil {
			t.Fatal(err)
		}
		buses = append(buses, b)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		js := buses[len(buses)-1].js
		for _, b := range buses {
			b.Close()
		}
		if js.Conn().IsConnected() {
			_ = js.DeleteKeyValue(ctx, buses[0].bucket)
		}
	})
	return buses
}

func TestRouteBucketHasTTL(t *testing.T) {
	b := routeBuses(t, 90*time.Second, "a")[0]
	st, err := b.kv.Status(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if st.TTL() != 90*time.Second {
		t.Fatalf("bucket TTL = %v", st.TTL())
	}
}

func TestRouteExpiresAfterCrash(t *testing.T) {
	buses := routeBuses(t, 2*time.Second, "crashed", "survivor")
	crashed, survivor := buses[0], buses[1]
	id := &agentv1.Identity{Fleet: "f", Site: "s", Node: "n"}
	crashed.Connected(t.Context(), gateway.Conn{Identity: id, SessionID: "s1", Since: time.Now()})
	if err := survivor.Reachable(t.Context(), id); err != nil {
		t.Fatalf("reachable while connected: %v", err)
	}
	// Killed without a clean shutdown: no Disconnected, no refresh.
	crashed.nc.Close()
	deadline := time.Now().Add(10 * time.Second)
	for survivor.Reachable(t.Context(), id) == nil {
		if time.Now().After(deadline) {
			t.Fatal("the crashed replica's route never expired")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func TestRefreshKeepsLiveRoutes(t *testing.T) {
	b := routeBuses(t, 2*time.Second, "a")[0]
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- b.RefreshRoutes(ctx) }()
	id := &agentv1.Identity{Fleet: "f", Site: "s", Cluster: "c"}
	b.Connected(t.Context(), gateway.Conn{Identity: id, SessionID: "s1", Since: time.Now()})
	time.Sleep(5 * time.Second) // well past the TTL
	r, err := b.Lookup(t.Context(), id)
	cancel()
	if err != nil || r.Replica != "a" || r.Session != "s1" {
		t.Fatalf("live route after the TTL: %+v %v", r, err)
	}
	if err = <-done; err != nil {
		t.Fatalf("RefreshRoutes: %v", err)
	}
}

func TestRefreshPass(t *testing.T) {
	id := &agentv1.Identity{Fleet: "f", Site: "s", Node: "n"}
	conn := func(session string) gateway.Conn {
		return gateway.Conn{Identity: id, SessionID: session, Since: time.Now()}
	}
	tests := []struct {
		name string
		// setup runs on replica a (which refreshes) and replica b.
		setup       func(t *testing.T, a, b *Bus)
		wantReplica string // "" means no route
		wantSession string
		// wantWrites is how many writes the two passes make (0: don't check).
		wantWrites uint64
	}{
		{
			name:        "refreshes its own route",
			setup:       func(t *testing.T, a, _ *Bus) { a.Connected(t.Context(), conn("s1")) },
			wantReplica: "a", wantSession: "s1", wantWrites: 2,
		},
		{
			name: "yields to a newer route on another replica",
			setup: func(t *testing.T, a, b *Bus) {
				a.Connected(t.Context(), conn("s1"))
				b.Connected(t.Context(), conn("s2"))
			},
			wantReplica: "b", wantSession: "s2", wantWrites: 0,
		},
		{
			name: "recreates a route that expired while the tunnel stayed up",
			setup: func(t *testing.T, a, _ *Bus) {
				a.Connected(t.Context(), conn("s1"))
				if err := a.kv.Purge(t.Context(), tokens(id)); err != nil {
					t.Fatal(err)
				}
			},
			wantReplica: "a", wantSession: "s1",
		},
		{
			name: "adopts its own route written again elsewhere",
			setup: func(t *testing.T, a, _ *Bus) {
				a.Connected(t.Context(), conn("s1"))
				// Same content, new revision (as if a refresh's reply was lost).
				data, _ := json.Marshal(Route{Replica: "a", Session: "s1"})
				if _, err := a.kv.Put(t.Context(), tokens(id), data); err != nil {
					t.Fatal(err)
				}
			},
			wantReplica: "a", wantSession: "s1",
		},
		{
			name: "never brings back a disconnected session's route",
			setup: func(t *testing.T, a, _ *Bus) {
				a.Connected(t.Context(), conn("s1"))
				a.Disconnected(t.Context(), conn("s1"), "bye")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			buses := routeBuses(t, time.Minute, "a", "b")
			a, b := buses[0], buses[1]
			tt.setup(t, a, b)
			before := revision(t, a, id)
			a.refreshPass(t.Context(), 0)
			a.refreshPass(t.Context(), 0)
			if tt.wantReplica == "b" || tt.wantWrites > 0 {
				if got := revision(t, a, id) - before; got != tt.wantWrites {
					t.Errorf("writes = %d, want %d", got, tt.wantWrites)
				}
			}
			r, err := b.Lookup(t.Context(), id)
			if tt.wantReplica == "" {
				if !errors.Is(err, jetstream.ErrKeyNotFound) && !errors.Is(err, jetstream.ErrKeyDeleted) {
					t.Fatalf("route = %+v, %v; want none", r, err)
				}
				return
			}
			if err != nil || r.Replica != tt.wantReplica || r.Session != tt.wantSession {
				t.Fatalf("route = %+v, %v; want %s/%s", r, err, tt.wantReplica, tt.wantSession)
			}
		})
	}
}

// revision is the bucket's current revision for id's route (0 if none).
func revision(t *testing.T, b *Bus, id *agentv1.Identity) uint64 {
	t.Helper()
	e, err := b.kv.Get(t.Context(), tokens(id))
	if err != nil {
		return 0
	}
	return e.Revision()
}
