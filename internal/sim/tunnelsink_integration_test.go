//go:build integration

package sim

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/garymackenzie/blueprint/internal/hub/app"
	"github.com/garymackenzie/blueprint/internal/hub/ca"
	"github.com/garymackenzie/blueprint/internal/hub/config"
)

// unique makes fleet names unique per run: the hub keeps identities, so a
// re-run against the same database must not reuse them with new keys.
func unique(t *testing.T, name string) string {
	t.Helper()
	b := make([]byte, 3)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return name + hex.EncodeToString(b)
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

// startHub runs a real lab bp-hub (auto-approve, dev API) and returns its
// machine API and tunnel URLs.
func startHub(t *testing.T) (api, tunnelURL string) {
	t.Helper()
	dbURL := os.Getenv("BP_TEST_DATABASE_URL")
	if dbURL == "" {
		if os.Getenv("BP_REQUIRE_POSTGRES") == "1" {
			t.Fatal("BP_TEST_DATABASE_URL is not set but BP_REQUIRE_POSTGRES=1")
		}
		t.Skip("BP_TEST_DATABASE_URL not set")
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tunnelAddr := freeAddr(t)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- app.Serve(ctx, config.Config{
			HTTPAddr: ln.Addr().String(), DatabaseURL: dbURL, ShutdownTimeout: 5 * time.Second, DevAPIToken: "sim-token",
			CA: ca.Config{Mode: ca.ModeLab, Dir: filepath.Join(t.TempDir(), "ca")}, AutoApprove: true, MaxOffline: time.Hour,
			Tunnel: config.Tunnel{Addr: tunnelAddr, Hostnames: []string{"127.0.0.1"}, Heartbeat: time.Second, Revalidate: time.Minute},
		}, slog.New(slog.DiscardHandler), ln)
	}()
	t.Cleanup(func() {
		stop()
		if err := <-done; err != nil {
			t.Errorf("hub: %v", err)
		}
	})
	return "http://" + ln.Addr().String(), "wss://" + tunnelAddr + "/v1/tunnel"
}

// runSink runs the sink until every tunnel is up, sends the fleet's initial
// state through it, then stops it.
func runSink(t *testing.T, s *TunnelSink, r *Runner) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, r.Agents(), ready) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("sink: %v", err)
	}
	if up := s.WaitConnected(ctx, 30*time.Second); up != len(r.Agents()) {
		cancel()
		t.Fatalf("%d of %d tunnels up: %v", up, len(r.Agents()), <-done)
	}
	if err := r.Connect(ctx); err != nil {
		t.Fatal(err)
	}
	b := &strings.Builder{}
	if err := r.WriteMetrics(b); err != nil || !strings.Contains(b.String(), "bp_sim_tunnels_connected ") {
		t.Fatalf("metrics: %v\n%s", err, b)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("sink stopped with: %v", err)
	}
}

func TestTunnelSinkAgainstRealHub(t *testing.T) {
	api, tunnelURL := startHub(t)
	state := t.TempDir()
	fleet := NewFleet(unique(t, "simit"), 2, 7)

	first := &TunnelSink{HubURL: api, TunnelURL: tunnelURL, DevToken: "sim-token", StateDir: state, MinBackoff: 50 * time.Millisecond}
	r := NewRunner(fleet, first, Options{})
	runSink(t, first, r)
	if first.Sent() == 0 {
		t.Fatal("no snapshot frames sent")
	}

	// A restarted simulator resumes the same identities from its state dir
	// (a fresh key would be held by the hub, like a cloned disk).
	second := &TunnelSink{HubURL: api, TunnelURL: tunnelURL, DevToken: "sim-token", StateDir: state, MinBackoff: 50 * time.Millisecond}
	runSink(t, second, NewRunner(fleet, second, Options{}))

	// In-memory state needs a fleet the hub hasn't seen.
	memFleet := NewFleet(unique(t, "simmem"), 1, 7)
	mem := &TunnelSink{HubURL: api, TunnelURL: tunnelURL, DevToken: "sim-token", MinBackoff: 50 * time.Millisecond}
	runSink(t, mem, NewRunner(memFleet, mem, Options{}))

	// Again without its keys: the hub holds every re-registration for review
	// (like cloned disks), so, like real agents, they wait and never connect.
	again := &TunnelSink{HubURL: api, TunnelURL: tunnelURL, DevToken: "sim-token"}
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- again.Run(ctx, NewRunner(memFleet, again, Options{}).Agents(), ready) }()
	<-ready
	if up := again.WaitConnected(ctx, 2*time.Second); up != 0 {
		t.Fatalf("%d held agents connected", up)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("stopping held agents: %v", err)
	}
}

func TestTunnelSinkErrors(t *testing.T) {
	api, tunnelURL := startHub(t)
	agents := NewRunner(NewFleet(unique(t, "simerr"), 1, 1), NewCountingSink(), Options{}).Agents()
	ready := make(chan struct{})
	bad := &TunnelSink{HubURL: api, TunnelURL: tunnelURL, DevToken: "wrong"}
	if err := bad.Run(context.Background(), agents, ready); err == nil || !strings.Contains(err.Error(), "dev API token") {
		t.Fatalf("wrong dev token: %v", err)
	}
	insecure := &TunnelSink{HubURL: "http://hub.example:8080", TunnelURL: tunnelURL, DevToken: "x"}
	if err := insecure.Run(context.Background(), agents, ready); err == nil {
		t.Fatal("plain http to another host accepted without the lab switch")
	}
	// A frame for an agent the sink doesn't run is an error; one for a known
	// agent whose tunnel isn't up is dropped and counted.
	s := &TunnelSink{Log: slog.New(slog.DiscardHandler)}
	if err := s.Send(context.Background(), agents[0].Snapshot(100)[0]); err == nil {
		t.Fatal("frame for an unknown agent accepted")
	}
	if err := s.Send(context.Background(), agents[0].Hello()); err != nil {
		t.Fatalf("hello should be skipped: %v", err)
	}
}
