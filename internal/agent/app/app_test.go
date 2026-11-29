package app

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/config"
	"github.com/garymackenzie/blueprint/internal/agent/identity"
	"github.com/garymackenzie/blueprint/internal/pki"
)

func testConfig() config.Config {
	return config.Config{
		Mode:     agentv1.AgentMode_AGENT_MODE_NODE,
		Identity: &agentv1.Identity{Fleet: "retail", Site: "store-0042", Node: "node-a"},
		HTTPAddr: "127.0.0.1:0",
	}
}

func TestHandlerEndpoints(t *testing.T) {
	t.Parallel()
	h := Handler(testConfig())
	tests := []struct {
		method, path string
		wantCode     int
		wantBody     string
	}{
		{http.MethodGet, "/healthz", http.StatusOK, `"ok"`},
		{http.MethodGet, "/readyz", http.StatusOK, `"ok"`},
		{http.MethodGet, "/metrics", http.StatusOK, `bp_agent_info{mode="node"`},
		{http.MethodPost, "/healthz", http.StatusMethodNotAllowed, ""},
		{http.MethodGet, "/nope", http.StatusNotFound, ""},
	}
	for _, tt := range tests {
		t.Run(tt.method+tt.path, func(t *testing.T) {
			t.Parallel()
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequestWithContext(context.Background(), tt.method, tt.path, nil))
			if rec.Code != tt.wantCode || !strings.Contains(rec.Body.String(), tt.wantBody) {
				t.Fatalf("got %d %q", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestServeAndShutdown(t *testing.T) {
	t.Parallel()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	log := slog.New(slog.DiscardHandler)
	go func() { done <- Serve(ctx, testConfig(), log, ln) }()

	url := "http://" + ln.Addr().String() + "/metrics"
	var body string
	for range 50 {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			body = string(b)
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(body, "process_resident_memory_bytes") {
		t.Fatalf("metrics not served over the listener: %q", body)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not stop")
	}
}

func TestRunListenError(t *testing.T) {
	t.Parallel()
	cfg := testConfig()
	cfg.HTTPAddr = "256.0.0.1:1" // invalid address
	if err := Run(context.Background(), cfg, slog.New(slog.DiscardHandler)); err == nil {
		t.Fatal("expected listen error")
	}
}

func TestModeName(t *testing.T) {
	t.Parallel()
	c := testConfig()
	if got := modeName(c); got != "node" {
		t.Fatalf("modeName = %q", got)
	}
	c.Mode = agentv1.AgentMode_AGENT_MODE_CLUSTER
	if got := modeName(c); got != "cluster" {
		t.Fatalf("modeName = %q", got)
	}
}

func TestIdentityManagerSetup(t *testing.T) {
	t.Parallel()
	log := slog.New(slog.DiscardHandler)
	cfg := testConfig()
	if m, _, err := identityManager(cfg, log); m != nil || err != nil {
		t.Fatalf("no hub: %v, %v", m, err)
	}
	cluster := cfg
	cluster.Mode, cluster.HubURL = agentv1.AgentMode_AGENT_MODE_CLUSTER, "https://hub"
	cluster.Identity = &agentv1.Identity{Fleet: "retail", Site: "s", Cluster: "edge-1"}
	if _, _, err := identityManager(cluster, log); err == nil {
		t.Fatal("cluster agent outside Kubernetes should fail to build its Secret store")
	}
	bad := cfg
	bad.HubURL = "ftp://hub"
	if _, _, err := identityManager(bad, log); err == nil {
		t.Fatal("bad hub URL accepted")
	}
	missingCA := cfg
	missingCA.HubURL, missingCA.HubCAFile = "https://hub", filepath.Join(t.TempDir(), "nope.pem")
	if _, _, err := identityManager(missingCA, log); err == nil {
		t.Fatal("missing CA file accepted")
	}
	badCA := cfg
	badCA.HubURL, badCA.HubCAFile = "https://hub", filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(badCA.HubCAFile, []byte("not a cert"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := identityManager(badCA, log); err == nil {
		t.Fatal("bad CA bundle accepted")
	}
	ok := cfg
	ok.HubURL, ok.StateDir, ok.RegistrationToken = "wss://hub.example.com/tunnel", t.TempDir(), "bpr_x"
	m, _, err := identityManager(ok, log)
	if err != nil || m == nil || m.Token != "bpr_x" {
		t.Fatalf("node with hub: %v, %v", m, err)
	}
	_ = m.Facts() // reads the real host: must not panic
	m.OnIdentity(identity.State{})
}

// A node agent pointed at a hub but without a token or identity keeps serving.
func TestServeWithoutTokenKeepsServing(t *testing.T) {
	t.Parallel()
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cfg := testConfig()
	cfg.HubURL, cfg.StateDir = "http://127.0.0.1:1", t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, cfg, slog.New(slog.DiscardHandler), ln) }()
	url := "http://" + ln.Addr().String() + "/healthz"
	served := false
	for range 50 {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
		if resp, getErr := http.DefaultClient.Do(req); getErr == nil {
			_ = resp.Body.Close()
			served = resp.StatusCode == http.StatusOK
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // the manager has given up by now
	if !served {
		t.Fatal("health endpoint not served")
	}
	select {
	case err = <-done:
		t.Fatalf("agent stopped without a token: %v", err)
	default:
	}
	cancel()
	if err = <-done; err != nil {
		t.Fatalf("Serve: %v", err)
	}
	bad := testConfig()
	bad.HubURL = "ftp://x"
	ln2, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if err = Serve(context.Background(), bad, slog.New(slog.DiscardHandler), ln2); err == nil {
		t.Fatal("bad hub URL accepted by Serve")
	}
}

// errStore fails every load, standing in for a Secret with broken RBAC.
type errStore struct{ identity.FileStore }

func (errStore) Load(context.Context) (identity.State, error) {
	return identity.State{}, errors.New("forbidden")
}

func TestRunIdentityRetriesAndStops(t *testing.T) {
	t.Parallel()
	log := slog.New(slog.DiscardHandler)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	m := &identity.Manager{Store: errStore{}, Token: "bpr_x"}
	if err := runIdentity(ctx, m, log); err != nil {
		t.Fatalf("store failure should be retried until shutdown, got %v", err)
	}
	none := &identity.Manager{Store: identity.FileStore{Dir: t.TempDir()}}
	if err := runIdentity(context.Background(), none, log); err != nil {
		t.Fatalf("no token: %v", err)
	}
}

func TestInsecureHubDisablesRegistration(t *testing.T) {
	t.Parallel()
	cfg := testConfig()
	cfg.HubURL, cfg.StateDir = "ws://hub.internal:8080/tunnel", t.TempDir()
	if m, _, err := identityManager(cfg, slog.New(slog.DiscardHandler)); m != nil || err != nil {
		t.Fatalf("plain-http hub without a token should disable registration without failing: %v, %v", m, err)
	}
	cfg.RegistrationToken = "bpr_x"
	if _, _, err := identityManager(cfg, slog.New(slog.DiscardHandler)); !errors.Is(err, identity.ErrInsecureHub) {
		t.Fatalf("plain-http hub with a token must fail: %v", err)
	}
	cfg.AllowInsecureHub = true // the lab switch
	if m, tun, err := identityManager(cfg, slog.New(slog.DiscardHandler)); m == nil || tun == nil || err != nil {
		t.Fatalf("lab switch should enable registration: %v, %v", m, err)
	}
}

func TestHubRoots(t *testing.T) {
	t.Parallel()
	ca, err := pki.NewRootCA("test root", time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	inter, err := ca.NewIntermediate("test intermediate", time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	chain := []*x509.Certificate{inter.Cert, ca.Cert}
	if hubRoots([]byte("pem"), chain) != nil || hubRoots(nil, nil) != nil {
		t.Fatal("roots built although BP_HUB_CA is set or there is no chain")
	}
	pool := hubRoots(nil, chain)
	if pool == nil {
		t.Fatal("no roots")
	}
	if _, err = inter.Cert.Verify(x509.VerifyOptions{Roots: pool}); err != nil {
		t.Fatalf("blueprint root not trusted: %v", err)
	}
	// The hub's chain ends at its CA (an intermediate): that is the anchor.
	key, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	gw, err := inter.IssueServer([]string{"hub.lab"}, key.Public(), time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	anchored := hubRoots(nil, []*x509.Certificate{inter.Cert})
	if _, err = gw.Verify(x509.VerifyOptions{Roots: anchored, DNSName: "hub.lab"}); err != nil {
		t.Fatalf("gateway certificate from the anchor not trusted: %v", err)
	}
}
