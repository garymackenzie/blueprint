//go:build integration

package sim

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/garymackenzie/blueprint/internal/hub/app"
	"github.com/garymackenzie/blueprint/internal/hub/ca"
	"github.com/garymackenzie/blueprint/internal/hub/config"
	"github.com/garymackenzie/blueprint/internal/hub/servertls"
	hubstore "github.com/garymackenzie/blueprint/internal/hub/store"
)

// startHubTLS runs a real lab bp-hub that holds its own certificate
// (--tls-mode blueprint), so it serves registrations carried by site relays
// itself (ADR-0022). It returns the machine API and tunnel URLs and the lab
// root agents trust for the hub.
func startHubTLS(t *testing.T) (api, tunnelURL string, root []byte) {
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
	tunnelAddr, caDir := freeAddr(t), filepath.Join(t.TempDir(), "ca")
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- app.Serve(ctx, config.Config{
			HTTPAddr: ln.Addr().String(), DatabaseURL: dbURL, ShutdownTimeout: 5 * time.Second, DevAPIToken: "sim-token",
			CA: ca.Config{Mode: ca.ModeLab, Dir: caDir}, AutoApprove: true, MaxOffline: time.Hour,
			TLS: servertls.Config{Mode: servertls.ModeBlueprint, Hostnames: []string{"127.0.0.1"}},
			Tunnel: config.Tunnel{
				Addr: tunnelAddr, Hostnames: []string{"127.0.0.1"}, Heartbeat: time.Second, Revalidate: time.Minute,
				RelayMaxRegistration: 8,
			},
		}, slog.New(slog.DiscardHandler), ln)
	}()
	t.Cleanup(func() {
		stop()
		if herr := <-done; herr != nil {
			t.Errorf("hub: %v", herr)
		}
	})
	api = "https://" + ln.Addr().String()
	eventually(t, "lab CA written", 30*time.Second, func() bool {
		root, err = os.ReadFile(filepath.Join(caDir, "root.pem"))
		return err == nil && len(root) > 0
	})
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(root)
	hc := &http.Client{Timeout: time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}}}
	eventually(t, "hub serving HTTPS", 30*time.Second, func() bool {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, api+"/healthz", nil)
		resp, err := hc.Do(req)
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	})
	return api, "wss://" + tunnelAddr + "/v1/tunnel", root
}

// TestRelayRegistrationEndToEnd: node agents with no direct route to the
// hub enrol through their site relay, renew through it, and stay connected
// through it (#136, ADR-0022), with a blind relay and with a trusted one,
// which still carries registration blind.
func TestRelayRegistrationEndToEnd(t *testing.T) {
	api, tunnelURL, root := startHubTLS(t)
	pool, err := hubstore.Open(context.Background(), os.Getenv("BP_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	for _, trusted := range []bool{false, true} {
		name := "relreg"
		if trusted {
			name = "relregt"
		}
		fleet := NewFleet(unique(t, name), 1, 4)
		if trusted {
			if err = (&hubstore.RelayTrust{Pool: pool}).Set(context.Background(), fleet.Name, hubstore.TrustTrusted, "test", ""); err != nil {
				t.Fatal(err)
			}
		}
		relayRegistration(t, pool, fleet, &TunnelSink{
			HubURL: api, TunnelURL: tunnelURL, HubCA: root,
			DevToken: "sim-token", MinBackoff: 50 * time.Millisecond,
			Relay: true, RegisterThroughRelay: true, NoDirect: true,
			RelayTimings: RelayTimings{ProbeInterval: 2 * time.Second, MinDirect: 5 * time.Second},
		})
	}
}

func relayRegistration(t *testing.T, pool *pgxpool.Pool, fleet *Fleet, s *TunnelSink) {
	t.Helper()
	agents := NewRunner(fleet, s, Options{}).Agents()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, agents, ready) }()
	<-ready
	if up := s.WaitConnected(ctx, 2*time.Minute); up != len(agents) {
		t.Fatalf("%d of %d agents connected", up, len(agents))
	}
	eventually(t, "every agent connected through the relay", time.Minute, func() bool { return s.Relayed() == len(agents) })
	if s.BlockedDials() == 0 {
		t.Fatal("no direct dial was refused: the test isn't blocking the hub")
	}

	site, nodes := fleet.Sites[0].Name, len(fleet.Sites[0].NodeNames)
	// Every node agent enrolled through the relay, which the hub recorded.
	var relayed int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM registrations
		WHERE fleet_id = $1 AND site_id = $2 AND mode = 'node' AND via_relay IS NOT NULL`, fleet.Name, site).Scan(&relayed); err != nil || relayed != nodes {
		t.Fatalf("%d of %d node registrations arrived through the relay (%v)", relayed, nodes, err)
	}
	keys := func() map[string]string {
		out := map[string]string{}
		rows, qerr := pool.Query(context.Background(), `SELECT node_id, key_fingerprint FROM agents WHERE fleet_id = $1 AND site_id = $2 AND mode = 'node'`, fleet.Name, site)
		if qerr != nil {
			return out
		}
		defer rows.Close()
		for rows.Next() {
			var node, fp string
			if rows.Scan(&node, &fp) == nil {
				out[node] = fp
			}
		}
		return out
	}
	before := keys()
	if len(before) != nodes {
		t.Fatalf("%d node agents issued, want %d", len(before), nodes)
	}

	// Renewal, still without a direct route: new keys, and back online
	// through the relay with the new certificates.
	s.RenewNow()
	took := eventually(t, "every node agent renewed through the relay", time.Minute, func() bool {
		after := keys()
		for node, fp := range before {
			if after[node] == "" || after[node] == fp {
				return false
			}
		}
		return true
	})
	t.Logf("%d node agents renewed through the relay in %s", nodes, took.Round(time.Millisecond))
	eventually(t, "every agent back through the relay after renewal", time.Minute, func() bool {
		return s.Connected() == len(agents) && s.Relayed() == len(agents)
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("sink: %v", err)
	}
}
