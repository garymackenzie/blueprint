package tunnel

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/pki"
	"github.com/garymackenzie/blueprint/internal/protocol"
)

var id = &agentv1.Identity{Fleet: "lab", Site: "bench", Node: "pi-1"}

// fakeGateway accepts tunnels, answers Hello, and records what it sees.
type fakeGateway struct {
	mu         sync.Mutex
	srv        *httptest.Server
	roots      *x509.CertPool
	conns      int
	heartbeats int
	serials    []string // client certificate serial per connection
	frames     chan *agentv1.Frame
	live       *websocket.Conn
	silent     bool // never ping (a hub that vanished without closing)
	// snapshotRequired is sent in HelloAck; lastHeartbeat is the latest one.
	snapshotRequired bool
	lastHeartbeat    *agentv1.Heartbeat
	capabilities     []string // from the last Hello
	relayAddresses   []string // from the last Hello
}

func newFakeGateway(t *testing.T, ca *pki.CA, root *x509.Certificate) *fakeGateway {
	t.Helper()
	g := &fakeGateway{frames: make(chan *agentv1.Frame, 16)}
	key, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.IssueServer([]string{"127.0.0.1"}, key.Public(), time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var chain [][]byte
	for _, c := range ca.ChainFor(leaf) {
		chain = append(chain, c.Raw)
	}
	g.srv = httptest.NewUnstartedServer(http.HandlerFunc(g.serve))
	g.srv.TLS = &tls.Config{
		MinVersion: tls.VersionTLS12, ClientAuth: tls.RequireAnyClientCert,
		Certificates: []tls.Certificate{{Certificate: chain, PrivateKey: key, Leaf: leaf}},
	}
	g.srv.StartTLS()
	t.Cleanup(g.srv.Close)
	g.roots = x509.NewCertPool()
	g.roots.AddCert(root)
	return g
}

func (g *fakeGateway) serve(w http.ResponseWriter, r *http.Request) {
	{
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{protocol.ID}, CompressionMode: websocket.CompressionNoContextTakeover})
		if err != nil {
			return
		}
		defer func() { _ = ws.CloseNow() }()
		g.mu.Lock()
		g.conns++
		g.serials = append(g.serials, r.TLS.PeerCertificates[0].SerialNumber.String())
		g.live = ws
		g.mu.Unlock()
		ctx := r.Context()
		_, data, err := ws.Read(ctx)
		if err != nil {
			return
		}
		hello := &agentv1.Frame{}
		if proto.Unmarshal(data, hello) != nil || hello.GetHello() == nil || hello.GetOrigin().GetNode() != "pi-1" {
			_ = ws.Close(websocket.StatusPolicyViolation, "bad hello")
			return
		}
		g.mu.Lock()
		g.capabilities = hello.GetHello().GetCapabilities()
		g.relayAddresses = hello.GetHello().GetRelayAddresses()
		g.mu.Unlock()
		ack, _ := proto.Marshal(&agentv1.Frame{Seq: 1, Origin: id, Body: &agentv1.Frame_HelloAck{HelloAck: &agentv1.HelloAck{
			ProtocolVersion: protocol.ID, SessionId: "s1", HeartbeatInterval: durationpb.New(50 * time.Millisecond),
			SnapshotRequired: g.snapshotRequired,
		}}})
		if ws.Write(ctx, websocket.MessageBinary, ack) != nil {
			return
		}
		if !g.silent { // like the real gateway: ping once per heartbeat interval
			pctx, stop := context.WithCancel(ctx)
			pinged := make(chan struct{})
			defer func() { stop(); <-pinged }()
			go func() {
				defer close(pinged)
				for pctx.Err() == nil {
					time.Sleep(50 * time.Millisecond)
					_ = ws.Ping(pctx)
				}
			}()
		}
		for {
			_, data, err = ws.Read(ctx)
			if err != nil {
				return
			}
			f := &agentv1.Frame{}
			if proto.Unmarshal(data, f) != nil {
				return
			}
			g.mu.Lock()
			if f.GetHeartbeat() != nil {
				g.heartbeats++
				g.lastHeartbeat = f.GetHeartbeat()
			}
			g.mu.Unlock()
			if f.GetHeartbeat() == nil {
				g.frames <- f
			}
		}
	}
}

func (g *fakeGateway) stats() (int, int, []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.conns, g.heartbeats, append([]string{}, g.serials...)
}

func testCA(t *testing.T) (*pki.CA, *x509.Certificate) {
	t.Helper()
	root, err := pki.NewRootCA("root", pki.RootValidity, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	ca, err := root.NewIntermediate("inter", pki.IntermediateValidity, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return ca, root.Cert
}

func agentCreds(t *testing.T, ca *pki.CA) Credentials {
	t.Helper()
	key, err := pki.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	der, err := pki.NewCSR(key, id)
	if err != nil {
		t.Fatal(err)
	}
	csr, _, _, err := pki.ParseCSR(der)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := ca.IssueAgent(csr, time.Hour, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var raw [][]byte
	for _, c := range ca.ChainFor(leaf) {
		raw = append(raw, c.Raw)
	}
	return Credentials{Certificate: tls.Certificate{Certificate: raw, PrivateKey: key, Leaf: leaf}, Identity: id, Mode: agentv1.AgentMode_AGENT_MODE_NODE}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTunnelConnectsHeartbeatsAndReconnects(t *testing.T) {
	t.Parallel()
	ca, root := testCA(t)
	g := newFakeGateway(t, ca, root)
	got := make(chan *agentv1.Frame, 4)
	c := &Client{
		URL: strings.Replace(g.srv.URL, "https://", "wss://", 1) + "/v1/tunnel", RootCAs: g.roots, Version: "test",
		MinBackoff: 10 * time.Millisecond, MaxBackoff: 50 * time.Millisecond,
		OnFrame:      func(_ context.Context, f *agentv1.Frame) { got <- f },
		Capabilities: []string{"mcp"},
	}
	var ended atomic.Int32
	c.OnSessionEnd = func() { ended.Add(1) }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()

	if err := c.Send(ctx, &agentv1.Frame{}); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("send before credentials: %v", err)
	}
	c.SetCredentials(agentCreds(t, ca))
	waitFor(t, "connection", c.Connected)
	waitFor(t, "heartbeats", func() bool { _, hb, _ := g.stats(); return hb >= 2 })

	// Agent → hub and hub → agent frames.
	if err := c.Send(ctx, &agentv1.Frame{Body: &agentv1.Frame_Ack{Ack: &agentv1.Ack{Seq: 7}}}); err != nil {
		t.Fatal(err)
	}
	select {
	case f := <-g.frames:
		if f.GetAck().GetSeq() != 7 || f.GetOrigin().GetNode() != "pi-1" {
			t.Fatalf("hub got %v", f)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("frame not received by hub")
	}
	g.mu.Lock()
	live := g.live
	g.mu.Unlock()
	msg, _ := proto.Marshal(&agentv1.Frame{Seq: 2, Origin: id, Body: &agentv1.Frame_Ack{Ack: &agentv1.Ack{Seq: 9}}})
	if err := live.Write(ctx, websocket.MessageBinary, msg); err != nil {
		t.Fatal(err)
	}
	select {
	case f := <-got:
		if f.GetAck().GetSeq() != 9 {
			t.Fatalf("agent got %v", f)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("frame not received by agent")
	}

	g.mu.Lock()
	caps := g.capabilities
	g.mu.Unlock()
	if len(caps) != 1 || caps[0] != "mcp" {
		t.Fatalf("Hello capabilities = %v", caps)
	}

	// The hub drops the connection: the agent reconnects by itself, and says
	// the session ended.
	_ = live.CloseNow()
	waitFor(t, "session end", func() bool { return ended.Load() >= 1 })
	waitFor(t, "reconnect", func() bool { n, _, _ := g.stats(); return n >= 2 })
	waitFor(t, "connected again", c.Connected)

	// Renewal: the agent reconnects with the new certificate.
	c.SetCredentials(agentCreds(t, ca))
	waitFor(t, "reconnect after renewal", func() bool { n, _, _ := g.stats(); return n >= 3 })
	_, _, serials := g.stats()
	if serials[len(serials)-1] == serials[0] {
		t.Fatal("reconnected with the old certificate")
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("run: %v", err)
	}
}

func TestTunnelUnreachableHubBacksOff(t *testing.T) {
	t.Parallel()
	ca, _ := testCA(t)
	var delays []time.Duration
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &Client{
		URL: "wss://127.0.0.1:1/v1/tunnel", MinBackoff: time.Second, MaxBackoff: 8 * time.Second,
		Jitter: func(max time.Duration) time.Duration { return max }, // worst case, to check the ceiling
		Sleep: func(ctx context.Context, d time.Duration) error {
			delays = append(delays, d)
			if len(delays) == 6 {
				cancel()
			}
			return ctx.Err()
		},
	}
	c.SetCredentials(agentCreds(t, ca))
	if err := c.Run(ctx); err != nil {
		t.Fatal(err)
	}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 8 * time.Second, 8 * time.Second}
	for i, d := range want {
		if delays[i] != d {
			t.Fatalf("delays %v, want %v", delays, want)
		}
	}
	// Full jitter: the default draws anywhere in [0, ceiling].
	c2 := &Client{}
	c2.init()
	for range 100 {
		if d := c2.backoff(3); d < 0 || d > 8*time.Second {
			t.Fatalf("jittered delay %v out of range", d)
		}
	}
}

func TestRunWithoutCredentialsWaits(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	c := &Client{URL: "wss://127.0.0.1:1/v1/tunnel"}
	if err := c.Run(ctx); err != nil || c.Connected() {
		t.Fatalf("run: %v", err)
	}
}

func TestTunnelDetectsSilentHub(t *testing.T) {
	t.Parallel()
	ca, root := testCA(t)
	g := newFakeGateway(t, ca, root)
	g.silent = true
	c := &Client{
		URL: strings.Replace(g.srv.URL, "https://", "wss://", 1) + "/v1/tunnel", RootCAs: g.roots,
		MinBackoff: 10 * time.Millisecond, MaxBackoff: 50 * time.Millisecond,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	c.SetCredentials(agentCreds(t, ca))
	// Heartbeat writes still succeed, but nothing comes back: after three
	// intervals (150 ms) the agent gives up on the session and redials.
	waitFor(t, "redial after a silent hub", func() bool { n, _, _ := g.stats(); return n >= 2 })
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestStaleRenewalDoesNotCauseExtraReconnect(t *testing.T) {
	t.Parallel()
	ca, root := testCA(t)
	g := newFakeGateway(t, ca, root)
	c := &Client{URL: strings.Replace(g.srv.URL, "https://", "wss://", 1) + "/v1/tunnel", RootCAs: g.roots}
	c.SetCredentials(agentCreds(t, ca))
	c.SetCredentials(agentCreds(t, ca)) // renewed before the first dial: that dial already uses it
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	waitFor(t, "heartbeats", func() bool { _, hb, _ := g.stats(); return hb >= 4 })
	if n, _, _ := g.stats(); n != 1 {
		t.Fatalf("%d connections, want 1", n)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRenewalEndsBackoffEarly(t *testing.T) {
	t.Parallel()
	ca, _ := testCA(t)
	c := &Client{Sleep: func(ctx context.Context, _ time.Duration) error { <-ctx.Done(); return ctx.Err() }}
	c.SetCredentials(agentCreds(t, ca))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waited := make(chan error, 1)
	go func() { waited <- c.wait(ctx, time.Hour) }()
	c.SetCredentials(agentCreds(t, ca))
	select {
	case err := <-waited:
		if err != nil {
			t.Fatalf("wait: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("renewal did not end the backoff")
	}
	go func() { waited <- c.wait(ctx, time.Hour) }()
	cancel()
	if err := <-waited; !errors.Is(err, context.Canceled) {
		t.Fatalf("wait after cancel: %v", err)
	}
}

// TestReconnectEndsBackoffEarly: a reconnect request (the site relay is
// back) doesn't wait out a backoff that grew while the hub was unreachable.
func TestReconnectEndsBackoffEarly(t *testing.T) {
	t.Parallel()
	ca, _ := testCA(t)
	c := &Client{Sleep: func(ctx context.Context, _ time.Duration) error { <-ctx.Done(); return ctx.Err() }}
	c.SetCredentials(agentCreds(t, ca))
	waited := make(chan error, 1)
	go func() { waited <- c.wait(t.Context(), time.Hour) }()
	c.Reconnect()
	select {
	case err := <-waited:
		if err != nil {
			t.Fatalf("wait: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reconnect did not end the backoff")
	}
}

func TestHTTPSProxyRefused(t *testing.T) {
	t.Parallel()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://hub.example:8443/v1/tunnel", nil)
	tests := []struct {
		proxy   string
		wantErr bool
	}{{"", false}, {"http://proxy.corp:3128", false}, {"https://proxy.corp:443", true}}
	for _, tt := range tests {
		pick := refuseHTTPS(func(*http.Request) (*url.URL, error) {
			if tt.proxy == "" {
				return nil, nil
			}
			return url.Parse(tt.proxy)
		})
		u, err := pick(req)
		if tt.wantErr != errors.Is(err, ErrHTTPSProxy) {
			t.Fatalf("%q: %v", tt.proxy, err)
		}
		if !tt.wantErr && tt.proxy != "" && u.String() != tt.proxy {
			t.Fatalf("%q: got %v", tt.proxy, u)
		}
	}
}

func TestTunnelTrustsHubRootsFromCredentials(t *testing.T) {
	t.Parallel()
	ca, root := testCA(t)
	g := newFakeGateway(t, ca, root)
	c := &Client{URL: strings.Replace(g.srv.URL, "https://", "wss://", 1) + "/v1/tunnel"} // no RootCAs
	cr := agentCreds(t, ca)
	cr.HubRoots = g.roots // what the agent app derives from its own chain
	c.SetCredentials(cr)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	waitFor(t, "connection trusting the credentials' roots", c.Connected)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// fixedState is a StateSource with two chunks.
type fixedState struct{}

func (fixedState) Version() (uint64, []byte) { return 7, []byte("hash-of-seven") }

func (fixedState) Snapshot() (uint64, []byte, [][]*agentv1.Resource) {
	r := func(n string) *agentv1.Resource {
		return &agentv1.Resource{Key: &agentv1.ResourceKey{Layer: 1, Kind: "Package", Name: n}, ResourceVersion: "1", Json: []byte("{}")}
	}
	return 7, []byte("hash-of-seven"), [][]*agentv1.Resource{{r("a"), r("b")}, {r("c")}}
}

func TestTunnelSendsSnapshotsWhenAsked(t *testing.T) {
	t.Parallel()
	ca, root := testCA(t)
	g := newFakeGateway(t, ca, root)
	g.snapshotRequired = true
	c := &Client{URL: strings.Replace(g.srv.URL, "https://", "wss://", 1) + "/v1/tunnel", RootCAs: g.roots, State: fixedState{}}
	c.SetCredentials(agentCreds(t, ca))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()

	snapshot := func() string {
		t.Helper()
		var id string
		for i := range 2 {
			select {
			case f := <-g.frames:
				s := f.GetSnapshot()
				if s == nil || s.GetGeneration() != 7 || s.GetChunkCount() != 2 || s.GetChunkIndex() != uint32(i) || s.GetSnapshotId() == "" {
					t.Fatalf("chunk %d: %v", i, f)
				}
				if (i == 1) != (string(s.GetStateHash()) == "hash-of-seven") {
					t.Fatalf("hash on chunk %d: %q", i, s.GetStateHash())
				}
				if id != "" && s.GetSnapshotId() != id {
					t.Fatal("chunks of one snapshot carry different IDs")
				}
				id = s.GetSnapshotId()
			case <-time.After(5 * time.Second):
				t.Fatal("snapshot not sent")
			}
		}
		return id
	}
	first := snapshot() // HelloAck asked for one

	// The hub asks again: a new snapshot, under a new ID.
	g.mu.Lock()
	live := g.live
	g.mu.Unlock()
	msg, _ := proto.Marshal(&agentv1.Frame{Seq: 2, Origin: id, Body: &agentv1.Frame_Resync{Resync: &agentv1.ResyncRequest{Reason: agentv1.ResyncRequest_REASON_HASH_MISMATCH}}})
	if err := live.Write(ctx, websocket.MessageBinary, msg); err != nil {
		t.Fatal(err)
	}
	if second := snapshot(); second == first {
		t.Fatal("snapshot ID reused")
	}
	// Heartbeats carry the state's generation and hash.
	waitFor(t, "heartbeat with state", func() bool {
		g.mu.Lock()
		defer g.mu.Unlock()
		return g.lastHeartbeat.GetGeneration() == 7 && string(g.lastHeartbeat.GetStateHash()) == "hash-of-seven"
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// With no state source, the agent reports an empty state.
	gen, hash := EmptyState{}.Version()
	if gen != 0 || len(hash) != 32 {
		t.Fatalf("empty state: %d %x", gen, hash)
	}
}

// gatedState blocks in Snapshot until released, to send a frame meanwhile.
type gatedState struct {
	fixedState
	taking  chan struct{}
	release chan struct{}
}

func (g gatedState) Snapshot() (uint64, []byte, [][]*agentv1.Resource) {
	close(g.taking)
	<-g.release
	return g.fixedState.Snapshot()
}

func TestSendWaitsForSnapshotInFlight(t *testing.T) {
	t.Parallel()
	ca, root := testCA(t)
	g := newFakeGateway(t, ca, root)
	g.snapshotRequired = true
	st := gatedState{taking: make(chan struct{}), release: make(chan struct{})}
	c := &Client{URL: strings.Replace(g.srv.URL, "https://", "wss://", 1) + "/v1/tunnel", RootCAs: g.roots, State: st}
	c.SetCredentials(agentCreds(t, ca))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()

	<-st.taking // the snapshot is being taken
	sent := make(chan error, 1)
	go func() {
		sent <- c.Send(ctx, &agentv1.Frame{Body: &agentv1.Frame_Delta{Delta: &agentv1.StateDelta{BaseGeneration: 7, Generation: 8}}})
	}()
	select {
	case err := <-sent:
		t.Fatalf("Send returned (%v) while a snapshot was in flight", err)
	case <-time.After(50 * time.Millisecond):
	}
	// SendNow doesn't wait for the snapshot (MCP replies).
	if err := c.SendNow(ctx, &agentv1.Frame{Body: &agentv1.Frame_Mcp{Mcp: &agentv1.McpMessage{StreamId: "s"}}}); err != nil {
		t.Fatal(err)
	}
	select {
	case f := <-g.frames:
		if f.GetMcp() == nil {
			t.Fatalf("first frame is %v, want the MCP message", f)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SendNow's frame not received during the snapshot")
	}
	close(st.release)
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"snapshot", "snapshot", "delta"} {
		select {
		case f := <-g.frames:
			if got := map[bool]string{true: "snapshot", false: "delta"}[f.GetSnapshot() != nil]; got != want {
				t.Fatalf("frame %d is a %s, want a %s", i, got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("frame %d not received", i)
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestReconnectSessionResultsAndRelayHooks(t *testing.T) {
	t.Parallel()
	ca, root := testCA(t)
	g := newFakeGateway(t, ca, root)
	var (
		mu      sync.Mutex
		results []SessionResult
		creds   int
		dialled atomic.Int32
	)
	c := &Client{
		URL: strings.Replace(g.srv.URL, "https://", "wss://", 1) + "/v1/tunnel", RootCAs: g.roots,
		MinBackoff: 10 * time.Millisecond, MaxBackoff: 50 * time.Millisecond,
		RelayAddresses:  func() []string { return []string{"10.0.0.5:8444"} },
		OnCredentials:   func(Credentials) { mu.Lock(); creds++; mu.Unlock() },
		OnSessionResult: func(r SessionResult) { mu.Lock(); results = append(results, r); mu.Unlock() },
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialled.Add(1)
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		},
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	c.SetCredentials(agentCreds(t, ca))
	waitFor(t, "connection", c.Connected)
	g.mu.Lock()
	addrs := g.relayAddresses
	g.mu.Unlock()
	if len(addrs) != 1 || addrs[0] != "10.0.0.5:8444" || dialled.Load() != 1 {
		t.Fatalf("Hello relay addresses %v, custom dials %d", addrs, dialled.Load())
	}

	// Reconnect: a new connection at once, reported as a hub-closed session
	// from the agent's own close (the hub echoes the close frame).
	c.Reconnect()
	waitFor(t, "reconnect", func() bool { n, _, _ := g.stats(); return n == 2 })
	waitFor(t, "connected again", c.Connected)

	// The hub closing with a close frame is reported as HubClosed; a dropped
	// connection isn't.
	g.mu.Lock()
	live := g.live
	g.mu.Unlock()
	_ = live.Close(websocket.StatusGoingAway, "bye")
	waitFor(t, "third connection", func() bool { n, _, _ := g.stats(); return n == 3 })
	waitFor(t, "connected", c.Connected)
	g.mu.Lock()
	live = g.live
	g.mu.Unlock()
	_ = live.CloseNow()
	waitFor(t, "fourth connection", func() bool { n, _, _ := g.stats(); return n == 4 })
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if creds != 1 || len(results) < 3 {
		t.Fatalf("credentials hook %d, results %v", creds, results)
	}
	if !results[1].Established || !results[1].HubClosed {
		t.Fatalf("hub going away reported as %+v", results[1])
	}
	if !results[2].Established || results[2].HubClosed {
		t.Fatalf("dropped connection reported as %+v", results[2])
	}
}

func TestDialTLSHook(t *testing.T) {
	t.Parallel()
	ca, root := testCA(t)
	g := newFakeGateway(t, ca, root)
	var servers []string
	c := &Client{
		URL: strings.Replace(g.srv.URL, "https://", "wss://", 1) + "/v1/tunnel", RootCAs: g.roots,
		DialTLS: func(ctx context.Context, network, addr string, hub *tls.Config) (net.Conn, error) {
			servers = append(servers, hub.ServerName)
			var d net.Dialer
			raw, err := d.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			tc := tls.Client(raw, hub)
			return tc, tc.HandshakeContext(ctx)
		},
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	c.SetCredentials(agentCreds(t, ca))
	waitFor(t, "connection over DialTLS", c.Connected)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(servers) != 1 || servers[0] != "127.0.0.1" {
		t.Fatalf("hub TLS server names %v", servers)
	}
}
