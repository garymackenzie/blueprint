//go:build integration

package scale

import (
	"context"
	"math"
	mrand "math/rand/v2"
	"testing"
	"time"

	"golang.org/x/sync/errgroup"

	hubstore "github.com/garymackenzie/blueprint/internal/hub/store"
	"github.com/garymackenzie/blueprint/internal/sim"
	"github.com/garymackenzie/blueprint/test/hubtest"
)

// pickSites chooses the cut-off sites: frac of the fleet (at least one),
// the same for the same seed.
func pickSites(f *sim.Fleet, frac float64, seed uint64) map[string]bool {
	names := make([]string, 0, len(f.Sites))
	for _, s := range f.Sites {
		names = append(names, s.Name)
	}
	r := mrand.New(mrand.NewPCG(seed, 0x637574))
	r.Shuffle(len(names), func(i, j int) { names[i], names[j] = names[j], names[i] })
	n := max(1, int(math.Round(frac*float64(len(names)))))
	out := map[string]bool{}
	for _, s := range names[:n] {
		out[s] = true
	}
	return out
}

// resynced counts agents whose last full sync moved between two reads,
// skipping those in skip.
func resynced(before, after map[string]Stored, skip map[string]bool) int {
	n := 0
	for id, a := range after {
		if !skip[id] && !a.LastFullSync.Equal(before[id].LastFullSync) {
			n++
		}
	}
	return n
}

// TestHarness checks the harness on a tiny fleet: the hub's tunnel count,
// the driver's churn reaching the hub's history, and every agent in sync.
func TestHarness(t *testing.T) {
	dbURL := hubtest.DatabaseURL(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool, err := hubstore.Open(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	hub := hubtest.Start(t, dbURL, time.Second, nil)
	fleet := sim.NewFleet("harness"+hubtest.RandHex(t), 2, 3)
	router := &Router{Agent: HubAgentID}
	runner := sim.NewRunner(fleet, router, sim.Options{Tick: 100 * time.Millisecond, ChurnPerTick: 0.5, Seed: 3})
	agents := runner.Agents()
	sink := hub.Sink()
	router.Default = sink
	g, gctx := errgroup.WithContext(ctx)
	ready := make(chan struct{})
	g.Go(func() error { return sink.Run(gctx, agents, ready) })
	defer func() {
		cancel()
		if werr := g.Wait(); werr != nil {
			t.Errorf("simulation: %v", werr)
		}
	}()
	select {
	case <-ready:
	case <-gctx.Done():
		return // the deferred Wait reports why
	}
	if up := sink.WaitConnected(gctx, 30*time.Second); up != len(agents) {
		t.Fatalf("%d of %d tunnels up", up, len(agents))
	}
	if n, terr := hubtest.Tunnels(gctx, hub.HTTPAddr); terr != nil || n != len(agents) {
		t.Fatalf("hub tunnels %d (%v), want %d", n, terr, len(agents))
	}

	began := time.Now()
	drv := hubtest.NewDriver(runner, 100*time.Millisecond)
	g.Go(func() error { return drv.Run(gctx) })
	router.Record(true)
	hubtest.Sleep(gctx, 2*time.Second)
	router.Record(false)
	drv.SetChurn(gctx, false)

	var st map[string]Stored
	for deadline := time.Now().Add(30 * time.Second); ; {
		if st, err = ReadAgents(gctx, pool, fleet.Name); err != nil {
			t.Fatal(err)
		}
		in := 0
		drv.Call(gctx, func(context.Context) {
			for _, a := range agents {
				got, ok := st[HubAgentID(a.Identity())]
				if InSync(a, got, ok) {
					in++
				}
			}
		})
		if in == len(agents) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d agents in sync: %+v", in, len(agents), st)
		}
		hubtest.Sleep(gctx, 200*time.Millisecond)
	}
	stored, err := ReadStoredTimes(gctx, pool, fleet.Name, began)
	if err != nil {
		t.Fatal(err)
	}
	if res := MatchLag(router.Sent(), stored); res.Overall.Count == 0 || len(res.Missing) > 0 {
		t.Fatalf("lag of %d sent deltas: %+v, %d missing", len(router.Sent()), res.Overall, len(res.Missing))
	}
	after, err := ReadAgents(gctx, pool, fleet.Name)
	if err != nil {
		t.Fatal(err)
	}
	if n := resynced(st, after, nil); n != 0 {
		t.Fatalf("%d agents resynced with nothing going on", n)
	}
	if cut := pickSites(fleet, 0.1, 1); len(cut) != 1 {
		t.Fatalf("cut %v: at least one site", cut)
	}
}
