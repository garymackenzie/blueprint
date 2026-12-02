//go:build integration

package app

import (
	"context"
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
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/identity"
	"github.com/garymackenzie/blueprint/internal/agent/tunnel"
	"github.com/garymackenzie/blueprint/internal/hub/ca"
	"github.com/garymackenzie/blueprint/internal/hub/config"
	"github.com/garymackenzie/blueprint/internal/hub/store"
	"github.com/garymackenzie/blueprint/internal/logging"
	"github.com/garymackenzie/blueprint/internal/protocol"
)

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

// TestTunnelEndToEnd: an agent gets its identity from bp-hub, opens a tunnel
// with it, completes the handshake, and is disconnected once revoked.
func TestTunnelEndToEnd(t *testing.T) {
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
	api := "http://" + ln.Addr().String()
	tunnelAddr := freeAddr(t)
	caDir := filepath.Join(t.TempDir(), "ca")
	// With NATS available, the hub publishes connect/disconnect events there.
	natsURL := os.Getenv("BP_TEST_NATS_URL")
	nsBytes := make([]byte, 3)
	if _, err = rand.Read(nsBytes); err != nil {
		t.Fatal(err)
	}
	natsNS := "it" + hex.EncodeToString(nsBytes) // a stream of its own: tests share the NATS server
	var natsEvents chan *nats.Msg
	if natsURL != "" {
		nc, natsErr := nats.Connect(natsURL)
		if natsErr != nil {
			t.Fatal(natsErr)
		}
		t.Cleanup(nc.Close)
		natsEvents = make(chan *nats.Msg, 16)
		if _, natsErr = nc.ChanSubscribe("bp.ns."+natsNS+".agent.events.lab.bench.>", natsEvents); natsErr != nil {
			t.Fatal(natsErr)
		}
		if natsErr = nc.Flush(); natsErr != nil {
			t.Fatal(natsErr)
		}
	}
	expectEvent := func(typ, node string) {
		t.Helper()
		if natsEvents == nil {
			return
		}
		timeout := time.After(10 * time.Second)
		for {
			select {
			case m := <-natsEvents:
				var ev struct{ Type, Replica, Node string }
				if json.Unmarshal(m.Data, &ev) == nil && ev.Type == typ && ev.Replica == "it-hub" && ev.Node == node {
					return
				}
			case <-timeout:
				t.Fatalf("no %s event on NATS", typ)
			}
		}
	}
	hubCtx, stopHub := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(hubCtx, config.Config{
			HTTPAddr: ln.Addr().String(), DatabaseURL: dbURL, ShutdownTimeout: 5 * time.Second, DevAPIToken: "it-token",
			CA: ca.Config{Mode: ca.ModeLab, Dir: caDir}, AutoApprove: true, MaxOffline: time.Hour,
			Tunnel: config.Tunnel{
				Addr: tunnelAddr, Hostnames: []string{"127.0.0.1"}, Heartbeat: time.Second, Revalidate: 200 * time.Millisecond,
				NATSURL: natsURL, ReplicaID: "it-hub", NATSNamespace: natsNS,
			},
		}, log, ln)
	}()
	t.Cleanup(func() {
		stopHub()
		if serveErr := <-done; serveErr != nil {
			t.Errorf("serve: %v", serveErr)
		}
	})
	plain := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	post := func(path string, body string) (int, []byte) {
		req, reqErr := http.NewRequestWithContext(context.Background(), http.MethodPost, api+path, strings.NewReader(body))
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		req.Header.Set("Authorization", "Bearer it-token")
		resp, doErr := plain.Do(req)
		if doErr != nil {
			return 0, nil
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}
	var tok struct{ Token string }
	deadline := time.Now().Add(30 * time.Second)
	for tok.Token == "" {
		if code, b := post("/api/v1/registration-tokens", `{"fleet":"lab","site":"bench"}`); code == http.StatusCreated {
			_ = json.Unmarshal(b, &tok)
		} else if time.Now().After(deadline) {
			t.Fatalf("token: %d", code)
		} else {
			time.Sleep(100 * time.Millisecond)
		}
	}

	// The agent gets its identity over the registration API (plain http is
	// allowed to localhost).
	suffix := make([]byte, 4)
	if _, err = rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	host := "tun-" + hex.EncodeToString(suffix)
	client, err := identity.NewClient(api, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	idCtx, gotIdentity := context.WithTimeout(context.Background(), 30*time.Second)
	defer gotIdentity()
	var st identity.State
	m := &identity.Manager{
		Store: identity.FileStore{Dir: t.TempDir()}, Hub: client, Mode: agentv1.AgentMode_AGENT_MODE_NODE, Token: tok.Token,
		Facts:      func() identity.Facts { return identity.Facts{Hostname: host, Serial: "T-" + host} },
		Backoff:    identity.Backoff{Min: 20 * time.Millisecond, Max: 100 * time.Millisecond},
		OnIdentity: func(s identity.State) { st = s; gotIdentity() },
	}
	_ = m.Run(idCtx)
	if len(st.Chain) == 0 {
		t.Fatal("agent got no identity")
	}
	id, _, _ := st.Identity()

	rootPEM, err := os.ReadFile(filepath.Join(caDir, "root.pem"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(rootPEM)
	var raw [][]byte
	for _, c := range st.Chain {
		raw = append(raw, c.Raw)
	}
	dial := func() (*websocket.Conn, int, error) {
		hc := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{
			RootCAs: roots, MinVersion: tls.VersionTLS12,
			Certificates: []tls.Certificate{{Certificate: raw, PrivateKey: st.Key, Leaf: st.Chain[0]}},
		}}}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		conn, resp, dialErr := websocket.Dial(ctx, "wss://"+tunnelAddr+"/v1/tunnel", &websocket.DialOptions{
			HTTPClient: hc, Subprotocols: []string{protocol.ID}, CompressionMode: websocket.CompressionNoContextTakeover,
		})
		code := 0
		if resp != nil {
			code = resp.StatusCode
			if resp.Body != nil {
				_ = resp.Body.Close()
			}
		}
		return conn, code, dialErr
	}
	ws, _, err := dial()
	if err != nil {
		t.Fatalf("tunnel dial: %v", err)
	}
	if ws.Subprotocol() != protocol.ID {
		t.Fatalf("subprotocol %q", ws.Subprotocol())
	}
	data, err := proto.Marshal(&agentv1.Frame{Seq: 1, Origin: id, Body: &agentv1.Frame_Hello{Hello: &agentv1.Hello{
		Mode: agentv1.AgentMode_AGENT_MODE_NODE, AgentVersion: "it", ProtocolVersions: protocol.Supported(),
	}}})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err = ws.Write(ctx, websocket.MessageBinary, data); err != nil {
		t.Fatal(err)
	}
	_, data, err = ws.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ack := &agentv1.Frame{}
	if err = proto.Unmarshal(data, ack); err != nil || ack.GetHelloAck().GetSessionId() == "" || ack.GetHelloAck().GetHeartbeatInterval().AsDuration() != time.Second {
		t.Fatalf("hello ack: %v %v", ack, err)
	}
	expectEvent("connected", host)

	// State: the agent sends a full snapshot; the hub stores it (through NATS
	// and the ingest workers when NATS is configured, directly otherwise).
	pod := &agentv1.Resource{
		Key:             &agentv1.ResourceKey{Layer: agentv1.Layer_LAYER_WORKLOADS, ApiVersion: "v1", Kind: "Pod", Namespace: "shop", Name: "till"},
		ResourceVersion: "7", Json: []byte(`{"phase":"Running"}`),
	}
	stateHash := protocol.HashOf([]*agentv1.Resource{pod})
	sendFrame := func(seq uint64, f *agentv1.Frame) {
		t.Helper()
		f.Seq, f.Origin = seq, id
		b, mErr := proto.Marshal(f)
		if mErr != nil {
			t.Fatal(mErr)
		}
		if wErr := ws.Write(ctx, websocket.MessageBinary, b); wErr != nil {
			t.Fatal(wErr)
		}
	}
	sendFrame(2, &agentv1.Frame{Body: &agentv1.Frame_Snapshot{Snapshot: &agentv1.StateSnapshot{
		SnapshotId: "it-1", Generation: 1, ChunkCount: 1, Resources: []*agentv1.Resource{pod}, StateHash: stateHash.Bytes(),
	}}})
	observedPool, err := store.Open(ctx, dbURL)
	if err != nil {
		t.Fatal(err)
	}
	defer observedPool.Close()
	observed := &store.Observed{Pool: observedPool}
	stateDeadline := time.Now().Add(10 * time.Second)
	for {
		st, stErr := observed.Agent(ctx, id)
		if stErr == nil && st.Known && st.Generation == 1 && st.Hash == stateHash {
			break
		}
		if time.Now().After(stateDeadline) {
			t.Fatalf("snapshot not stored: %+v %v", st, stErr)
		}
		time.Sleep(50 * time.Millisecond)
	}
	// A heartbeat whose hash disagrees makes the hub ask for a snapshot.
	var wrong protocol.StateHash
	sendFrame(3, &agentv1.Frame{Body: &agentv1.Frame_Heartbeat{Heartbeat: &agentv1.Heartbeat{Generation: 1, StateHash: wrong.Bytes()}}})
	rctx, rcancel := context.WithTimeout(ctx, 10*time.Second)
	for {
		_, data, err = ws.Read(rctx)
		if err != nil {
			rcancel()
			t.Fatalf("waiting for a resync request: %v", err)
		}
		f := &agentv1.Frame{}
		if proto.Unmarshal(data, f) == nil && f.GetResync() != nil {
			if f.GetResync().GetReason() != agentv1.ResyncRequest_REASON_HASH_MISMATCH {
				t.Fatalf("resync reason %v", f.GetResync().GetReason())
			}
			break
		}
	}
	rcancel()

	// Revoking the agent closes its live tunnel at the next re-validation.
	if code, b := post("/api/v1/agents/revoke", `{"fleet":"lab","site":"bench","node":"`+host+`"}`); code != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", code, b)
	}
	readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, _, err = ws.Read(readCtx); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("revoked tunnel not closed: %v", err)
	}
	expectEvent("disconnected", host)
	if natsURL != "" { // and the routing entry is gone (the tunnel's own context was cancelled by then)
		nc, natsErr := nats.Connect(natsURL)
		if natsErr != nil {
			t.Fatal(natsErr)
		}
		defer nc.Close()
		js, natsErr := jetstream.New(nc)
		if natsErr != nil {
			t.Fatal(natsErr)
		}
		kv, natsErr := js.KeyValue(ctx, "agent-routes-"+natsNS)
		if natsErr != nil {
			t.Fatal(natsErr)
		}
		if _, natsErr = kv.Get(ctx, "lab.bench._."+host); !errors.Is(natsErr, jetstream.ErrKeyNotFound) && !errors.Is(natsErr, jetstream.ErrKeyDeleted) {
			t.Fatalf("route left behind after disconnect: %v", natsErr)
		}
	}
	// And it can't reconnect.
	if _, code, dialErr := dial(); dialErr == nil || code != http.StatusForbidden {
		t.Fatalf("revoked agent reconnected: %v %d", dialErr, code)
	}
}

// TestAgentTunnelClientEndToEnd runs the real agent tunnel client against the
// real gateway: it connects with its registered certificate, and after a
// renewal (which retires the old key at the hub) reconnects with the new one.
func TestAgentTunnelClientEndToEnd(t *testing.T) {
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
	api := "http://" + ln.Addr().String()
	tunnelAddr := freeAddr(t)
	caDir := filepath.Join(t.TempDir(), "ca")
	hubCtx, stopHub := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(hubCtx, config.Config{
			HTTPAddr: ln.Addr().String(), DatabaseURL: dbURL, ShutdownTimeout: 5 * time.Second, DevAPIToken: "it-token",
			CA: ca.Config{Mode: ca.ModeLab, Dir: caDir}, AutoApprove: true, MaxOffline: time.Hour,
			Tunnel: config.Tunnel{Addr: tunnelAddr, Hostnames: []string{"127.0.0.1"}, Heartbeat: 200 * time.Millisecond, Revalidate: 200 * time.Millisecond},
		}, log, ln)
	}()
	t.Cleanup(func() {
		stopHub()
		if serveErr := <-done; serveErr != nil {
			t.Errorf("serve: %v", serveErr)
		}
	})
	plain := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	var tok struct{ Token string }
	deadline := time.Now().Add(30 * time.Second)
	for tok.Token == "" {
		req, reqErr := http.NewRequestWithContext(context.Background(), http.MethodPost, api+"/api/v1/registration-tokens", strings.NewReader(`{"fleet":"lab","site":"bench"}`))
		if reqErr != nil {
			t.Fatal(reqErr)
		}
		req.Header.Set("Authorization", "Bearer it-token")
		if resp, doErr := plain.Do(req); doErr == nil {
			_ = json.NewDecoder(resp.Body).Decode(&tok)
			_ = resp.Body.Close()
		}
		if tok.Token == "" {
			if time.Now().After(deadline) {
				t.Fatal("token")
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	rootPEM, err := os.ReadFile(filepath.Join(caDir, "root.pem"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(rootPEM)

	suffix := make([]byte, 4)
	if _, err = rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	host := "tc-" + hex.EncodeToString(suffix)
	idClient, err := identity.NewClient(api, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	tun := &tunnel.Client{
		URL: "wss://" + tunnelAddr + "/v1/tunnel", RootCAs: roots, Version: "it",
		MinBackoff: 20 * time.Millisecond, MaxBackoff: 200 * time.Millisecond,
	}
	var (
		mu      sync.Mutex
		renewed = make(chan struct{})
		count   int
	)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := &identity.Manager{
		Store: identity.FileStore{Dir: t.TempDir()}, Hub: idClient, Mode: agentv1.AgentMode_AGENT_MODE_NODE, Token: tok.Token,
		Facts:   func() identity.Facts { return identity.Facts{Hostname: host, Serial: "TC-" + host} },
		Backoff: identity.Backoff{Min: 20 * time.Millisecond, Max: 100 * time.Millisecond},
		// Cap waits so the first renewal happens ~300ms after the certificate
		// arrives instead of at half its 7-day life.
		Sleep: func(ctx context.Context, d time.Duration) error {
			t := time.NewTimer(min(d, 300*time.Millisecond))
			defer t.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				return nil
			}
		},
		OnIdentity: func(st identity.State) {
			id, mode, _ := st.Identity()
			raw := make([][]byte, 0, len(st.Chain))
			for _, c := range st.Chain {
				raw = append(raw, c.Raw)
			}
			tun.SetCredentials(tunnel.Credentials{Certificate: tls.Certificate{Certificate: raw, PrivateKey: st.Key, Leaf: st.Chain[0]}, Identity: id, Mode: mode})
			mu.Lock()
			count++
			if count == 2 {
				close(renewed)
			}
			mu.Unlock()
		},
	}
	go func() { _ = m.Run(ctx) }()
	go func() { _ = tun.Run(ctx) }()

	waitUntil := func(what string, cond func() bool) {
		t.Helper()
		end := time.Now().Add(20 * time.Second)
		for !cond() {
			if time.Now().After(end) {
				t.Fatalf("timed out waiting for %s", what)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	waitUntil("tunnel up", tun.Connected)
	select {
	case <-renewed:
	case <-time.After(20 * time.Second):
		t.Fatal("no renewal")
	}
	// The old key is now retired at the hub: re-validation closes any tunnel
	// still using it, and the client reconnects with the renewed certificate.
	// Connected can briefly report the old tunnel just as it is being
	// closed, so a send can fail with a closed connection: retry until one
	// goes out on the reconnected tunnel.
	time.Sleep(500 * time.Millisecond) // past a re-validation of any old tunnel
	end := time.Now().Add(20 * time.Second)
	for {
		waitUntil("tunnel up with the renewed certificate", tun.Connected)
		err = tun.Send(ctx, &agentv1.Frame{Body: &agentv1.Frame_Ack{Ack: &agentv1.Ack{Seq: 1}}})
		if err == nil {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("send over renewed tunnel: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
