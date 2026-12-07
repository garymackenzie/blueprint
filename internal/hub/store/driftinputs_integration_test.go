//go:build integration

package store

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/jackc/pgx/v5/pgxpool"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/drift"
	"github.com/garymackenzie/blueprint/internal/hub/render"
)

func TestDriftInputs(t *testing.T) {
	t.Parallel()
	o, clk := migratedObserved(t)
	ctx := context.Background()
	rendered := &Rendered{Pool: o.Pool}
	in := &DriftInputs{Observed: o, StaleAfter: 5 * time.Minute}
	id := render.TargetID{Fleet: "retail", Site: "store-1", Cluster: "edge"}
	var (
		edge = &agentv1.Identity{Fleet: "retail", Site: "store-1", Cluster: "edge"}
		pos1 = &agentv1.Identity{Fleet: "retail", Site: "store-1", Cluster: "edge", Node: "pos-1"}
		pos2 = &agentv1.Identity{Fleet: "retail", Site: "store-1", Cluster: "edge", Node: "pos-2"}
	)

	if _, err := in.Probe(ctx, id, time.Time{}); !errors.Is(err, render.ErrNotFound) {
		t.Fatalf("Probe before rendering: %v", err)
	}
	if _, err := in.Load(ctx, id); !errors.Is(err, render.ErrNotFound) {
		t.Fatalf("Load before rendering: %v", err)
	}
	body := `{"scopes":["Global"],"items":[]}`
	if _, err := rendered.Put(ctx, "retail", 3, []render.Result{okResult("store-1", "edge", body)}, true); err != nil {
		t.Fatal(err)
	}

	must(o.AddSnapshotChunk(ctx, edge, agentv1.AgentMode_AGENT_MODE_CLUSTER, snapshot("s1", 1, 10, pod("a", "1"))[0]))
	must(o.AddSnapshotChunk(ctx, pos1, nodeM, snapshot("s1", 4, 10)[0]))
	clk.add(10 * time.Minute) // pos-1 goes stale; pos-2 is only heard from
	must(o.Heartbeat(ctx, pos2, nodeM, &agentv1.Heartbeat{}))
	must(o.Heartbeat(ctx, edge, agentv1.AgentMode_AGENT_MODE_CLUSTER, &agentv1.Heartbeat{Generation: 1}))
	since := clk.now()

	p, err := in.Probe(ctx, id, since)
	if err != nil {
		t.Fatal(err)
	}
	if p.Render.Body != nil || p.Render.Revision != 3 || p.Render.Status != render.StatusOK || !p.ObservedSince.IsZero() {
		t.Errorf("probe = %+v", p)
	}
	edgeState, pos1State := must(o.Agent(ctx, edge)), must(o.Agent(ctx, pos1))
	wantAgents := []drift.AgentVersion{
		{ID: AgentKey(edge), Generation: 1, StateHash: hex.EncodeToString(edgeState.Hash.Bytes()), Synced: true},
		{ID: AgentKey(pos1), Generation: 4, StateHash: hex.EncodeToString(pos1State.Hash.Bytes()), Synced: true, Stale: true},
		{ID: AgentKey(pos2), StateHash: ""},
	}
	if diff := cmp.Diff(wantAgents, p.Agents); diff != "" {
		t.Errorf("agents (-want +got):\n%s", diff)
	}

	// A change after since is found, and the full load agrees with the probe.
	clk.add(time.Minute)
	must(o.ApplyDelta(ctx, edge, agentv1.AgentMode_AGENT_MODE_CLUSTER, &agentv1.StateDelta{
		BaseGeneration: 1, Generation: 2, Changes: []*agentv1.Change{upsert(pod("b", "1"))},
	}))
	if p, err = in.Probe(ctx, id, since); err != nil || !p.ObservedSince.Equal(clk.now()) {
		t.Fatalf("ObservedSince = %v, %v; want %v", p.ObservedSince, err, clk.now())
	}
	l, err := in.Load(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if string(l.Render.Body) != body || len(l.View.Objects("v1", "Pod")) != 2 || len(l.View.Agents()) != 3 {
		t.Errorf("load = %+v", l)
	}
	if drift.InputDigest(l.Render, l.Agents) != drift.InputDigest(p.Render, p.Agents) {
		t.Error("the probe and the load give different input digests")
	}
}

func TestDriftLock(t *testing.T) {
	t.Parallel()
	o, _ := migratedObserved(t)
	ctx := context.Background()
	in := &DriftInputs{Observed: o}
	id := render.TargetID{Fleet: "retail", Site: "store-1"}

	held, release := make(chan struct{}), make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ok, err := in.TryWithTarget(ctx, id, func(context.Context) error {
			close(held)
			<-release
			return nil
		})
		if !ok || err != nil {
			t.Errorf("first lock = %v, %v", ok, err)
		}
	}()
	<-held
	ran := false
	if ok, err := in.TryWithTarget(ctx, id, func(context.Context) error { ran = true; return nil }); ok || err != nil || ran {
		t.Errorf("second lock while held = %v, %v (ran %v)", ok, err, ran)
	}
	other := render.TargetID{Fleet: "retail", Site: "store-2"}
	if ok, err := in.TryWithTarget(ctx, other, func(context.Context) error { return nil }); !ok || err != nil {
		t.Errorf("another target's lock = %v, %v", ok, err)
	}
	close(release)
	wg.Wait()
	boom := errors.New("boom")
	if ok, err := in.TryWithTarget(ctx, id, func(context.Context) error { return boom }); !ok || !errors.Is(err, boom) {
		t.Errorf("lock after release = %v, %v", ok, err)
	}
}

// TestDriftLockOwnPool: workers that hold a target lock and then read
// through a small main pool must not deadlock (the hub did, once 4 workers
// held all 4 connections and each waited for a fifth).
func TestDriftLockOwnPool(t *testing.T) {
	t.Parallel()
	o, _ := migratedObserved(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	const workers = 4
	mainCfg := o.Pool.Config().Copy()
	mainCfg.MaxConns = 2
	small, err := pgxpool.NewWithConfig(ctx, mainCfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(small.Close)
	lockCfg := o.Pool.Config().Copy()
	lockCfg.MaxConns = workers + 1
	locks, err := pgxpool.NewWithConfig(ctx, lockCfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(locks.Close)
	in := &DriftInputs{Observed: &Observed{Pool: small}, Locks: locks}

	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		holding int
		allHeld = make(chan struct{})
	)
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := render.TargetID{Fleet: "retail", Site: fmt.Sprintf("store-%d", i)}
			ok, err := in.TryWithTarget(ctx, id, func(ctx context.Context) error {
				mu.Lock()
				if holding++; holding == workers {
					close(allHeld)
				}
				mu.Unlock()
				select { // every worker holds its lock before any reads
				case <-allHeld:
				case <-ctx.Done():
					return ctx.Err()
				}
				var one int
				return small.QueryRow(ctx, `SELECT 1`).Scan(&one)
			})
			if !ok || err != nil {
				t.Errorf("worker %d = %v, %v", i, ok, err)
			}
		}()
	}
	wg.Wait()
}
