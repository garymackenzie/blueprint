// Package hubtest runs a real lab hub in the test's own process, for the
// tests under test/ that drive simulated agents (internal/sim) against it:
// the scale test (#28) and the seeded drift scenarios (#37).
//
// Tests that use it need Postgres (BP_TEST_DATABASE_URL) and run with the
// integration tag; BP_TEST_NATS_URL puts the hub on NATS.
package hubtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/garymackenzie/blueprint/internal/hub/app"
	"github.com/garymackenzie/blueprint/internal/hub/ca"
	"github.com/garymackenzie/blueprint/internal/hub/config"
	"github.com/garymackenzie/blueprint/internal/hub/natsbus/natstest"
	"github.com/garymackenzie/blueprint/internal/sim"
)

// DevToken is the hub's dev API token.
const DevToken = "hubtest-token"

// DatabaseURL is the Postgres for the hub (BP_TEST_DATABASE_URL); the test
// is skipped without one, unless BP_REQUIRE_POSTGRES=1.
func DatabaseURL(t *testing.T) string {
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

// FreeAddr is a free 127.0.0.1 TCP address.
func FreeAddr(t *testing.T) string {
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

// RandHex is six random hex digits, to keep fleet names apart.
func RandHex(t *testing.T) string {
	t.Helper()
	b := make([]byte, 3)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// Hub is a running hub's addresses.
type Hub struct {
	HTTPAddr   string // the API and metrics
	TunnelAddr string // agents' tunnels
}

// Sink is a tunnel sink for simulated agents that connects to h.
func (h Hub) Sink() *sim.TunnelSink {
	return &sim.TunnelSink{
		HubURL: "http://" + h.HTTPAddr, TunnelURL: "wss://" + h.TunnelAddr + "/v1/tunnel", DevToken: DevToken, AllowInsecure: true,
	}
}

// Start runs a real lab hub (auto-approve, dev API) in this process, through
// NATS when BP_TEST_NATS_URL is set, until the test ends. Its log is
// discarded unless BP_TEST_HUB_LOG=1. configure, if not
// nil, changes the configuration before the hub starts.
func Start(t *testing.T, dbURL string, heartbeat time.Duration, configure func(*config.Config)) Hub {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tunnelAddr := FreeAddr(t)
	natsNS := natstest.Namespace(t, os.Getenv("BP_TEST_NATS_URL"), "hubtest")
	cfg := config.Config{
		HTTPAddr: ln.Addr().String(), DatabaseURL: dbURL, ShutdownTimeout: 10 * time.Second, DevAPIToken: DevToken,
		CA: ca.Config{Mode: ca.ModeLab, Dir: filepath.Join(t.TempDir(), "ca")}, AutoApprove: true, MaxOffline: time.Hour,
		Tunnel: config.Tunnel{
			Addr: tunnelAddr, Hostnames: []string{"127.0.0.1"}, Heartbeat: heartbeat, Revalidate: time.Minute,
			NATSURL: os.Getenv("BP_TEST_NATS_URL"), ReplicaID: "test-hub", NATSNamespace: natsNS,
			IngestWorkers: 8, HistoryMonths: 1,
		},
	}
	if configure != nil {
		configure(&cfg)
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	log := slog.New(slog.DiscardHandler)
	if os.Getenv("BP_TEST_HUB_LOG") == "1" {
		log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	go func() { done <- app.Serve(ctx, cfg, log, ln) }()
	t.Cleanup(func() {
		stop()
		if err := <-done; err != nil {
			t.Errorf("hub: %v", err)
		}
	})
	return Hub{HTTPAddr: ln.Addr().String(), TunnelAddr: tunnelAddr}
}

// Tunnels reads bp_hub_tunnels from the hub's metrics.
func Tunnels(ctx context.Context, httpAddr string) (int, error) {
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

// Driver owns every change to the simulated agents: churn ticks and the
// test's own changes run on one goroutine, so each agent's deltas leave in
// generation order.
type Driver struct {
	runner *sim.Runner
	tick   time.Duration
	do     chan func(context.Context)
	churn  chan bool
}

// NewDriver drives runner, stepping it every tick while churn is on.
func NewDriver(runner *sim.Runner, tick time.Duration) *Driver {
	return &Driver{runner: runner, tick: tick, do: make(chan func(context.Context)), churn: make(chan bool)}
}

// Run drives the simulation until ctx ends.
func (d *Driver) Run(ctx context.Context) error {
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

// Call runs f on the driver and waits for it.
func (d *Driver) Call(ctx context.Context, f func(context.Context)) {
	done := make(chan struct{})
	select {
	case d.do <- func(ctx context.Context) { f(ctx); close(done) }:
		<-done
	case <-ctx.Done():
	}
}

// SetChurn turns churn on or off; it reports false if ctx ended first.
func (d *Driver) SetChurn(ctx context.Context, on bool) bool {
	select {
	case d.churn <- on:
		return true
	case <-ctx.Done():
		return false
	}
}

// Sleep waits for d or until ctx ends.
func Sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}
