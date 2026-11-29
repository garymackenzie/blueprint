//go:build integration

package app

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/identity"
	"github.com/garymackenzie/blueprint/internal/hub/ca"
	"github.com/garymackenzie/blueprint/internal/hub/config"
	"github.com/garymackenzie/blueprint/internal/hub/servertls"
	"github.com/garymackenzie/blueprint/internal/logging"
	"github.com/garymackenzie/blueprint/internal/pki"
)

// TestLabRegistrationEndToEnd runs the lab flow a non-developer would use: a
// hub with a lab CA and auto-approve, an admin creating a token, and a machine
// registering over HTTP and receiving a certificate that verifies against the
// lab root.
func TestLabRegistrationEndToEnd(t *testing.T) {
	dbURL := os.Getenv("BP_TEST_DATABASE_URL")
	if dbURL == "" {
		if os.Getenv("BP_REQUIRE_POSTGRES") == "1" {
			t.Fatal("BP_TEST_DATABASE_URL is not set but BP_REQUIRE_POSTGRES=1")
		}
		t.Skip("BP_TEST_DATABASE_URL not set")
	}
	log, err := logging.New(io.Discard, "info", "json")
	if err != nil {
		t.Fatal(err)
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + ln.Addr().String()
	caDir := filepath.Join(t.TempDir(), "ca")

	// A private client without keep-alives: a pooled or speculatively dialled
	// connection that never sends a request would hold graceful shutdown open
	// for up to 5s (net/http treats such connections as active until then).
	hc := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, config.Config{
			HTTPAddr: ln.Addr().String(), DatabaseURL: dbURL, ShutdownTimeout: 5 * time.Second,
			DevAPIToken: "it-token", CA: ca.Config{Mode: ca.ModeLab, Dir: caDir}, AutoApprove: true,
		}, log, ln)
	}()
	t.Cleanup(func() {
		hc.CloseIdleConnections()
		cancel()
		if serveErr := <-done; serveErr != nil {
			t.Errorf("serve: %v", serveErr)
		}
	})

	post := func(path, token string, body any, out any) int {
		t.Helper()
		b, marshalErr := json.Marshal(body)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		req, reqErr := http.NewRequestWithContext(context.Background(), http.MethodPost, base+path, bytes.NewReader(b))
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, doErr := hc.Do(req)
		if doErr != nil {
			return 0
		}
		defer func() { _ = resp.Body.Close() }()
		if out != nil {
			_ = json.NewDecoder(resp.Body).Decode(out)
		}
		return resp.StatusCode
	}

	// Wait for readiness via the registration route existing.
	deadline := time.Now().Add(30 * time.Second)
	for post("/v1/register/status", "", map[string]any{"csr": []byte{1}}, nil) != http.StatusBadRequest {
		if time.Now().After(deadline) {
			t.Fatal("hub never served registration")
		}
		time.Sleep(100 * time.Millisecond)
	}

	var tok struct{ Token string }
	if code := post("/api/v1/registration-tokens", "it-token", map[string]any{"fleet": "lab", "site": "bench"}, &tok); code != http.StatusCreated || tok.Token == "" {
		t.Fatalf("create token: %d", code)
	}

	key, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	regCSR, err := pki.NewRegistrationCSR(key)
	if err != nil {
		t.Fatal(err)
	}
	suffix := make([]byte, 4)
	if _, err = rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	host := "pi-" + hex.EncodeToString(suffix) // unique across runs on a shared database
	var reg struct {
		Status   string
		Identity *struct{ Fleet, Site, Node string }
	}
	if code := post("/v1/register", "", map[string]any{
		"token": tok.Token, "mode": "node", "csr": regCSR,
		"facts": map[string]any{"hostname": host, "serial": "IT-" + host},
	}, &reg); code != http.StatusOK || reg.Status != "approved" || reg.Identity == nil || reg.Identity.Node != host {
		t.Fatalf("register: %d %+v", code, reg)
	}

	idCSR, err := pki.NewCSR(key, &agentv1.Identity{Fleet: "lab", Site: "bench", Node: host})
	if err != nil {
		t.Fatal(err)
	}
	var cert struct {
		ChainPEM string `json:"chain_pem"`
	}
	if code := post("/v1/register/certificate", "", map[string]any{"csr": idCSR}, &cert); code != http.StatusOK {
		t.Fatalf("certificate: %d", code)
	}
	chain, err := pki.ParseCertsPEM([]byte(cert.ChainPEM))
	if err != nil {
		t.Fatal(err)
	}
	rootPEM, err := os.ReadFile(filepath.Join(caDir, "root.pem"))
	if err != nil {
		t.Fatal(err)
	}
	roots, err := pki.ParseCertsPEM(rootPEM)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(roots[0])
	id, _, err := pki.VerifyAgent(chain[0], chain[1:], pool, time.Now())
	if err != nil || id.GetNode() != host {
		t.Fatalf("verify: %v, %v", id, err)
	}
	// A second first-issue is refused; renewal with the same key works.
	if code := post("/v1/register/certificate", "", map[string]any{"csr": idCSR}, nil); code != http.StatusConflict {
		t.Fatalf("second issue: %d", code)
	}
	// Renewal: a CSR for a new key, signed by the current key.
	renewBody := func(cur *ecdsa.PrivateKey) (map[string]any, *ecdsa.PrivateKey) {
		t.Helper()
		next, keyErr := pki.NewKey()
		if keyErr != nil {
			t.Fatal(keyErr)
		}
		csr, csrErr := pki.NewCSR(next, &agentv1.Identity{Fleet: "lab", Site: "bench", Node: host})
		if csrErr != nil {
			t.Fatal(csrErr)
		}
		sig, sigErr := pki.SignRenewal(cur, csr)
		if sigErr != nil {
			t.Fatal(sigErr)
		}
		return map[string]any{"csr": csr, "signature": sig}, next
	}
	var renewed struct {
		ChainPEM string `json:"chain_pem"`
	}
	body, next := renewBody(key)
	if code := post("/v1/renew", "", body, &renewed); code != http.StatusOK || renewed.ChainPEM == "" {
		t.Fatalf("renew: %d", code)
	}
	newChain, err := pki.ParseCertsPEM([]byte(renewed.ChainPEM))
	if err != nil || newChain[0].PublicKey.(*ecdsa.PublicKey).Equal(key.Public()) || !newChain[0].PublicKey.(*ecdsa.PublicKey).Equal(next.Public()) {
		t.Fatalf("renewed certificate is not for the new key: %v", err)
	}
	// The old key can't renew again.
	var staleResp struct{ Error string }
	if stale, _ := renewBody(key); post("/v1/renew", "", stale, &staleResp) != http.StatusForbidden {
		t.Fatalf("stale key renewed: %q", staleResp.Error)
	}
	// After the admin revokes the agent, renewal is refused.
	if code := post("/api/v1/agents/revoke", "it-token", map[string]any{"fleet": "lab", "site": "bench", "node": host}, nil); code != http.StatusNoContent {
		t.Fatalf("revoke agent: %d", code)
	}
	if after, _ := renewBody(next); post("/v1/renew", "", after, nil) != http.StatusForbidden {
		t.Fatal("renewed after revoke")
	}
}

// TestBlueprintTLS starts the hub serving HTTPS with a certificate from its own
// lab CA; a client that trusts only the lab root connects by IP.
func TestBlueprintTLS(t *testing.T) {
	dbURL := os.Getenv("BP_TEST_DATABASE_URL")
	if dbURL == "" {
		if os.Getenv("BP_REQUIRE_POSTGRES") == "1" {
			t.Fatal("BP_TEST_DATABASE_URL is not set but BP_REQUIRE_POSTGRES=1")
		}
		t.Skip("BP_TEST_DATABASE_URL not set")
	}
	log, err := logging.New(io.Discard, "info", "json")
	if err != nil {
		t.Fatal(err)
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	caDir := filepath.Join(t.TempDir(), "ca")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, config.Config{
			HTTPAddr: ln.Addr().String(), DatabaseURL: dbURL, ShutdownTimeout: 5 * time.Second,
			CA:  ca.Config{Mode: ca.ModeLab, Dir: caDir},
			TLS: servertls.Config{Mode: servertls.ModeBlueprint, Hostnames: []string{"127.0.0.1"}},
		}, log, ln)
	}()

	// The lab root appears once the hub has started.
	var rootPEM []byte
	deadline := time.Now().Add(30 * time.Second)
	for rootPEM == nil {
		if b, readErr := os.ReadFile(filepath.Join(caDir, "root.pem")); readErr == nil {
			rootPEM = b
		} else if time.Now().After(deadline) {
			t.Fatal("lab CA never created")
		} else {
			select {
			case serveErr := <-done:
				t.Fatalf("hub stopped during start-up: %v", serveErr)
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(rootPEM)
	hc := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		DisableKeepAlives: true, TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
	}}
	t.Cleanup(func() {
		hc.CloseIdleConnections()
		cancel()
		if serveErr := <-done; serveErr != nil {
			t.Errorf("serve: %v", serveErr)
		}
	})
	url := "https://" + ln.Addr().String() + "/healthz"
	for {
		req, reqErr := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		resp, getErr := hc.Do(req)
		if getErr == nil {
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK || resp.TLS == nil {
				t.Fatalf("healthz over TLS: %d", resp.StatusCode)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("HTTPS never served: %v", getErr)
		}
		time.Sleep(100 * time.Millisecond)
	}
	// A client that doesn't trust the lab root is refused.
	plain := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp, getErr := plain.Do(req); getErr == nil {
		_ = resp.Body.Close()
		t.Fatal("untrusted client accepted the hub certificate")
	}
}

// TestAgentIdentityAgainstHub runs the real agent identity client against
// bp-hub (lab CA, auto-approve, HTTPS from the lab CA): a machine with only the
// hub address, the hub's root and a registration token gets an identity and
// renews it with a new key.
func TestAgentIdentityAgainstHub(t *testing.T) {
	dbURL := os.Getenv("BP_TEST_DATABASE_URL")
	if dbURL == "" {
		if os.Getenv("BP_REQUIRE_POSTGRES") == "1" {
			t.Fatal("BP_TEST_DATABASE_URL is not set but BP_REQUIRE_POSTGRES=1")
		}
		t.Skip("BP_TEST_DATABASE_URL not set")
	}
	log, err := logging.New(io.Discard, "info", "json")
	if err != nil {
		t.Fatal(err)
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	caDir := filepath.Join(t.TempDir(), "ca")
	hubCtx, stopHub := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(hubCtx, config.Config{
			HTTPAddr: ln.Addr().String(), DatabaseURL: dbURL, ShutdownTimeout: 5 * time.Second, DevAPIToken: "it-token",
			CA: ca.Config{Mode: ca.ModeLab, Dir: caDir}, AutoApprove: true, MaxOffline: 24 * time.Hour,
			TLS: servertls.Config{Mode: servertls.ModeBlueprint, Hostnames: []string{"127.0.0.1"}},
		}, log, ln)
	}()
	t.Cleanup(func() {
		stopHub()
		if serveErr := <-done; serveErr != nil {
			t.Errorf("serve: %v", serveErr)
		}
	})
	var rootPEM []byte
	deadline := time.Now().Add(30 * time.Second)
	for rootPEM == nil {
		if b, readErr := os.ReadFile(filepath.Join(caDir, "root.pem")); readErr == nil {
			rootPEM = b
		} else if time.Now().After(deadline) {
			t.Fatal("lab CA never created")
		} else {
			time.Sleep(50 * time.Millisecond)
		}
	}
	base := "https://" + ln.Addr().String()
	client, err := identity.NewClient(base, rootPEM, false)
	if err != nil {
		t.Fatal(err)
	}
	client.HTTP.Transport.(*http.Transport).DisableKeepAlives = true

	// The admin creates a token (the agent itself never needs an admin token).
	adminTr := &http.Transport{DisableKeepAlives: true, TLSClientConfig: client.HTTP.Transport.(*http.Transport).TLSClientConfig}
	admin := &http.Client{Timeout: 10 * time.Second, Transport: adminTr}
	var tok struct{ Token string }
	for tok.Token == "" {
		req, reqErr := http.NewRequestWithContext(context.Background(), http.MethodPost, base+"/api/v1/registration-tokens",
			strings.NewReader(`{"fleet":"lab","site":"bench"}`))
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		req.Header.Set("Authorization", "Bearer it-token")
		if resp, doErr := admin.Do(req); doErr == nil {
			_ = json.NewDecoder(resp.Body).Decode(&tok)
			_ = resp.Body.Close()
		}
		if tok.Token == "" {
			if time.Now().After(deadline) {
				t.Fatal("could not create a token")
			}
			time.Sleep(100 * time.Millisecond)
		}
	}

	suffix := make([]byte, 4)
	if _, err = rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	host := "pi-" + hex.EncodeToString(suffix)
	stateDir := filepath.Join(t.TempDir(), "identity")
	agentCtx, stopAgent := context.WithTimeout(context.Background(), 60*time.Second)
	defer stopAgent()
	var states []identity.State
	m := &identity.Manager{
		Store: identity.FileStore{Dir: stateDir}, Hub: client, Mode: agentv1.AgentMode_AGENT_MODE_NODE, Token: tok.Token,
		Facts: func() identity.Facts { return identity.Facts{Hostname: host, Serial: "IT-" + host} },
		// Pretend half the certificate's life has passed, so it renews at once.
		Now:     func() time.Time { return time.Now().Add(4 * 24 * time.Hour) },
		Backoff: identity.Backoff{Min: 50 * time.Millisecond, Max: 200 * time.Millisecond},
		OnIdentity: func(st identity.State) {
			states = append(states, st)
			if len(states) == 2 {
				stopAgent()
			}
		},
	}
	if err = m.Run(agentCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("agent identity: %v (got %d certificates)", err, len(states))
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(rootPEM)
	for i, st := range states {
		id, _, verr := pki.VerifyAgent(st.Chain[0], st.Chain[1:], roots, time.Now())
		if verr != nil || id.GetNode() != host || id.GetSite() != "bench" {
			t.Fatalf("certificate %d: %v %v", i, id, verr)
		}
	}
	if !states[1].Chain[0].PublicKey.(*ecdsa.PublicKey).Equal(states[1].Key.Public()) ||
		states[0].Chain[0].PublicKey.(*ecdsa.PublicKey).Equal(states[1].Key.Public()) {
		t.Fatal("renewal did not rotate the key")
	}
	saved, err := identity.FileStore{Dir: stateDir}.Load(context.Background())
	if err != nil || !saved.Chain[0].Equal(states[1].Chain[0]) {
		t.Fatalf("saved state: %v", err)
	}
}
