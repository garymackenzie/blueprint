//go:build integration

package sim

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/app"
	"github.com/garymackenzie/blueprint/internal/hub/ca"
	"github.com/garymackenzie/blueprint/internal/hub/config"
	hubstore "github.com/garymackenzie/blueprint/internal/hub/store"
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
// whileConnected, if set, runs before the sink stops: frames still in flight
// would be cut off by the shutdown.
func runSink(t *testing.T, s *TunnelSink, r *Runner, whileConnected func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel() // also when a check fails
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
	if whileConnected != nil {
		whileConnected()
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
	runSink(t, first, r, func() {
		// Every agent's snapshot (sent by its tunnel client when the hub asked)
		// is stored, matching the agent's own generation and hash.
		pool, err := hubstore.Open(context.Background(), os.Getenv("BP_TEST_DATABASE_URL"))
		if err != nil {
			t.Fatal(err)
		}
		defer pool.Close()
		observed := &hubstore.Observed{Pool: pool}
		for _, a := range r.Agents() {
			gen, hash := a.Version()
			deadline := time.Now().Add(15 * time.Second)
			for {
				st, stErr := observed.Agent(context.Background(), registeredIdentity(a))
				if stErr == nil && st.Known && st.Generation == gen && bytes.Equal(st.Hash.Bytes(), hash) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("%s: stored %+v (%v), agent at generation %d", simKey(a.Identity()), st, stErr, gen)
				}
				time.Sleep(50 * time.Millisecond)
			}
		}
	})

	// A restarted simulator resumes the same identities from its state dir
	// (a fresh key would be held by the hub, like a cloned disk).
	second := &TunnelSink{HubURL: api, TunnelURL: tunnelURL, DevToken: "sim-token", StateDir: state, MinBackoff: 50 * time.Millisecond}
	runSink(t, second, NewRunner(fleet, second, Options{}), nil)

	// In-memory state needs a fleet the hub hasn't seen.
	memFleet := NewFleet(unique(t, "simmem"), 1, 7)
	mem := &TunnelSink{HubURL: api, TunnelURL: tunnelURL, DevToken: "sim-token", MinBackoff: 50 * time.Millisecond}
	runSink(t, mem, NewRunner(memFleet, mem, Options{}), nil)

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
	delta := &agentv1.Frame{Origin: agents[0].Identity(), Body: &agentv1.Frame_Delta{Delta: &agentv1.StateDelta{}}}
	if err := s.Send(context.Background(), delta); err == nil {
		t.Fatal("frame for an unknown agent accepted")
	}
	if err := s.Send(context.Background(), agents[0].Snapshot(100)[0]); err != nil {
		t.Fatalf("snapshots are the tunnel client's job and should be skipped: %v", err)
	}
	if err := s.Send(context.Background(), agents[0].Hello()); err != nil {
		t.Fatalf("hello should be skipped: %v", err)
	}
}

// registeredIdentity is the identity the lab hub assigns a simulated agent:
// the token's fleet and site, plus the node name (node agents get no cluster)
// or the cluster name.
func registeredIdentity(a *Agent) *agentv1.Identity {
	id := a.Identity()
	if a.Mode() == agentv1.AgentMode_AGENT_MODE_CLUSTER {
		return &agentv1.Identity{Fleet: id.GetFleet(), Site: id.GetSite(), Cluster: id.GetCluster()}
	}
	return &agentv1.Identity{Fleet: id.GetFleet(), Site: id.GetSite(), Node: id.GetNode()}
}

// TestSimulatedAgentsAnswerTools: the hub calls the simulated agents' MCP
// tools over their real tunnels (ADR-0016), as the demo does.
func TestSimulatedAgentsAnswerTools(t *testing.T) {
	api, tunnelURL := startHub(t)
	fleet := NewFleet(unique(t, "simtools"), 1, 11)
	sink := &TunnelSink{HubURL: api, TunnelURL: tunnelURL, DevToken: "sim-token", MinBackoff: 50 * time.Millisecond}
	r := NewRunner(fleet, sink, Options{})
	call := func(id *agentv1.Identity, tool, args string) string {
		t.Helper()
		path := strings.Join([]string{id.GetFleet(), id.GetSite(), orDash(id.GetCluster()), orDash(id.GetNode())}, "/")
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, api+"/api/v1/agents/"+path+"/tools/"+tool+"/call",
			strings.NewReader(`{"arguments":`+args+`}`))
		req.Header.Set("Authorization", "Bearer sim-token")
		var body []byte
		deadline := time.Now().Add(15 * time.Second)
		for {
			resp, err := http.DefaultClient.Do(req.Clone(context.Background()))
			if err == nil {
				body, _ = io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					return string(body)
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s on %s: %v %s", tool, path, err, body)
			}
			req.Body = io.NopCloser(strings.NewReader(`{"arguments":` + args + `}`))
			time.Sleep(200 * time.Millisecond)
		}
	}
	runSink(t, sink, r, func() {
		for _, a := range r.Agents() {
			id := registeredIdentity(a)
			if a.Mode() == agentv1.AgentMode_AGENT_MODE_NODE {
				if out := call(id, "get_node_inventory", `{"kind":"OSRelease"}`); !strings.Contains(out, `"kind":"OSRelease"`) {
					t.Errorf("node inventory: %s", out)
				}
				continue
			}
			logs := call(id, "get_logs", `{"namespace":"retail","pod":"pos-0","tailLines":20}`)
			if !strings.Contains(logs, "[redacted]") || strings.Contains(logs, "-pw@") || !strings.Contains(logs, `"untrusted":true`) {
				t.Errorf("logs not redacted: %s", logs)
			}
			if ev := call(id, "get_events", `{"namespace":"retail","name":"pos-0"}`); !strings.Contains(ev, `"reason":"Started"`) {
				t.Errorf("events: %s", ev)
			}
			if info := call(id, "get_cluster_info", `{}`); !strings.Contains(info, `"agentVersion":"bp-sim"`) {
				t.Errorf("cluster info: %s", info)
			}
		}
	})
}
