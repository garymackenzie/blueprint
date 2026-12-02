//go:build integration

package scale

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"math"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/garymackenzie/blueprint/internal/hub/app"
	"github.com/garymackenzie/blueprint/internal/hub/ca"
	"github.com/garymackenzie/blueprint/internal/hub/config"
	"github.com/garymackenzie/blueprint/internal/hub/natsbus/natstest"
	hubstore "github.com/garymackenzie/blueprint/internal/hub/store"
	"github.com/garymackenzie/blueprint/internal/sim"
)

// databaseURL is the Postgres for the hub (BP_TEST_DATABASE_URL); the test
// is skipped without one, unless BP_REQUIRE_POSTGRES=1.
func databaseURL(t *testing.T) string {
	t.Helper()
	dbURL := os.Getenv("BP_TEST_DATABASE_URL")
	if dbURL == "" {
		if os.Getenv("BP_REQUIRE_POSTGRES") == "1" {
			t.Fatal("BP_TEST_DATABASE_URL is not set but BP_REQUIRE_POSTGRES=1")
		}
		t.Skip("BP_TEST_DATABASE_URL not set")
	}
	return dbURL
}

func freeAddr(t *testing.T) string {
	t.Helper()
	var lc net.ListenConfig
	l, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

func randHex(t *testing.T) string {
	t.Helper()
	b := make([]byte, 3)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// startHub runs a real lab hub (auto-approve, dev API) in this process,
// through NATS when BP_TEST_NATS_URL is set; it returns the HTTP and tunnel
// addresses.
func startHub(t *testing.T, dbURL string, heartbeat time.Duration) (httpAddr, tunnelAddr string) {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tunnelAddr = freeAddr(t)
	natsNS := natstest.Namespace(t, os.Getenv("BP_TEST_NATS_URL"), "scale")
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- app.Serve(ctx, config.Config{
			HTTPAddr: ln.Addr().String(), DatabaseURL: dbURL, ShutdownTimeout: 10 * time.Second, DevAPIToken: "scale-token",
			CA: ca.Config{Mode: ca.ModeLab, Dir: filepath.Join(t.TempDir(), "ca")}, AutoApprove: true, MaxOffline: time.Hour,
			Tunnel: config.Tunnel{
				Addr: tunnelAddr, Hostnames: []string{"127.0.0.1"}, Heartbeat: heartbeat, Revalidate: time.Minute,
				NATSURL: os.Getenv("BP_TEST_NATS_URL"), ReplicaID: "scale-hub", NATSNamespace: natsNS,
				IngestWorkers: 8, HistoryMonths: 1,
			},
		}, slog.New(slog.DiscardHandler), ln)
	}()
	t.Cleanup(func() {
		stop()
		if err := <-done; err != nil {
			t.Errorf("hub: %v", err)
		}
	})
	return ln.Addr().String(), tunnelAddr
}

// hubTunnels reads bp_hub_tunnels from the hub's metrics.
func hubTunnels(ctx context.Context, httpAddr string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+httpAddr+"/metrics", nil)
	if err != nil {
		return 0, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, err
	}
	for line := range strings.SplitSeq(string(body), "\n") {
		if v, ok := strings.CutPrefix(line, "bp_hub_tunnels "); ok {
			f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
			return int(math.Round(f)), err
		}
	}
	return 0, fmt.Errorf("no bp_hub_tunnels metric")
}

// driver owns every change to the simulated agents: churn ticks and the
// test's own changes run on one goroutine, so each agent's deltas leave in
// generation order.
type driver struct {
	runner *sim.Runner
	tick   time.Duration
	do     chan func(context.Context)
	churn  chan bool
}

func (d *driver) run(ctx context.Context) error {
	t := time.NewTicker(d.tick)
	defer t.Stop()
	churn := true
	for {
		select {
		case <-ctx.Done():
			return nil
		case churn = <-d.churn:
		case f := <-d.do:
			f(ctx)
		case <-t.C:
			if churn {
				if err := d.runner.Step(ctx); err != nil {
					return fmt.Errorf("simulation step: %w", err)
				}
			}
		}
	}
}

// call runs f on the driver and waits for it.
func (d *driver) call(ctx context.Context, f func(context.Context)) {
	done := make(chan struct{})
	select {
	case d.do <- func(ctx context.Context) { f(ctx); close(done) }:
		<-done
	case <-ctx.Done():
	}
}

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

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// TestHarness checks the harness on a tiny fleet: the hub's tunnel count,
// the driver's churn reaching the hub's history, and every agent in sync.
func TestHarness(t *testing.T) {
	dbURL := databaseURL(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool, err := hubstore.Open(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	httpAddr, tunnelAddr := startHub(t, dbURL, time.Second)
	fleet := sim.NewFleet("harness"+randHex(t), 2, 3)
	router := &Router{Agent: HubAgentID}
	runner := sim.NewRunner(fleet, router, sim.Options{Tick: 100 * time.Millisecond, ChurnPerTick: 0.5, Seed: 3})
	agents := runner.Agents()
	sink := &sim.TunnelSink{
		HubURL: "http://" + httpAddr, TunnelURL: "wss://" + tunnelAddr + "/v1/tunnel", DevToken: "scale-token", AllowInsecure: true,
	}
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
	<-ready
	if up := sink.WaitConnected(gctx, 30*time.Second); up != len(agents) {
		t.Fatalf("%d of %d tunnels up", up, len(agents))
	}
	if n, terr := hubTunnels(gctx, httpAddr); terr != nil || n != len(agents) {
		t.Fatalf("hub tunnels %d (%v), want %d", n, terr, len(agents))
	}

	began := time.Now()
	drv := &driver{runner: runner, tick: 100 * time.Millisecond, do: make(chan func(context.Context)), churn: make(chan bool)}
	g.Go(func() error { return drv.run(gctx) })
	router.Record(true)
	sleep(gctx, 2*time.Second)
	router.Record(false)
	drv.churn <- false

	var st map[string]Stored
	for deadline := time.Now().Add(30 * time.Second); ; {
		if st, err = ReadAgents(gctx, pool, fleet.Name); err != nil {
			t.Fatal(err)
		}
		in := 0
		drv.call(gctx, func(context.Context) {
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
		sleep(gctx, 200*time.Millisecond)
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
