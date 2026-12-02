package gateway

import (
	"context"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/pki"
	"github.com/garymackenzie/blueprint/internal/protocol"
)

var nodeMode = agentv1.AgentMode_AGENT_MODE_NODE

// fakeDir is an in-memory Directory.
type fakeDir struct {
	mu      sync.Mutex
	keys    map[string]string
	revoked map[string]bool
	err     error // returned by every lookup when set (database down)
}

func (d *fakeDir) CurrentKey(_ context.Context, id *agentv1.Identity) (string, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err != nil {
		return "", false, d.err
	}
	k, ok := d.keys[identityKey(id)]
	if !ok {
		return "", false, ErrUnknownAgent
	}
	return k, d.revoked[identityKey(id)], nil
}

func (d *fakeDir) set(id *agentv1.Identity, fp string, revoked bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.keys[identityKey(id)], d.revoked[identityKey(id)] = fp, revoked
}

// recEvents records events.
type recEvents struct {
	mu       sync.Mutex
	log      []string
	sessions []string
	done     chan string
}

func (r *recEvents) Connected(_ context.Context, c Conn) {
	r.mu.Lock()
	r.log = append(r.log, "connected "+identityKey(c.Identity))
	r.sessions = append(r.sessions, c.SessionID)
	r.mu.Unlock()
}

func (r *recEvents) Disconnected(_ context.Context, c Conn, reason string) {
	r.mu.Lock()
	r.log = append(r.log, "disconnected "+identityKey(c.Identity))
	r.mu.Unlock()
	select {
	case r.done <- reason:
	default:
	}
}

type harness struct {
	t      *testing.T
	ca     *pki.CA
	dir    *fakeDir
	events *recEvents
	gw     *Gateway
	srv    *httptest.Server
	frames chan *agentv1.Frame
	roots  *x509.CertPool
}

func newHarness(t *testing.T, heartbeat time.Duration, tweak ...func(*Config)) *harness {
	t.Helper()
	root, err := pki.NewRootCA("root", pki.RootValidity, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	ca, err := root.NewIntermediate("inter", pki.IntermediateValidity, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{
		t: t, ca: ca, dir: &fakeDir{keys: map[string]string{}, revoked: map[string]bool{}},
		events: &recEvents{done: make(chan string, 8)}, frames: make(chan *agentv1.Frame, 8),
	}
	cfg := Config{
		Anchor: ca.Cert, Directory: h.dir, Events: h.events, Heartbeat: heartbeat, Revalidate: time.Hour,
		OnFrame: func(_ context.Context, _ Conn, f *agentv1.Frame) { h.frames <- f },
	}
	for _, fn := range tweak {
		fn(&cfg)
	}
	h.gw = New(cfg)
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
	mux := http.NewServeMux()
	mux.Handle(Path, h.gw)
	mux.HandleFunc(RelayPath, h.gw.ServeRelay)
	h.srv = httptest.NewUnstartedServer(mux)
	h.srv.Config.ConnContext = ConnContext
	h.srv.TLS = &tls.Config{
		MinVersion: tls.VersionTLS12, ClientAuth: tls.RequestClientCert,
		Certificates: []tls.Certificate{{Certificate: chain, PrivateKey: key, Leaf: leaf}},
	}
	h.srv.StartTLS()
	relayed := make(chan struct{})
	go func() { // relayed tunnels: same server, same TLS (as the hub's tunnel server)
		defer close(relayed)
		_ = h.srv.Config.Serve(tls.NewListener(h.gw.RelayListener(), h.srv.TLS))
	}()
	t.Cleanup(func() { h.srv.Close(); _ = h.gw.RelayListener().Close(); <-relayed })
	h.roots = x509.NewCertPool()
	h.roots.AddCert(root.Cert)
	return h
}

type agent struct {
	id    *agentv1.Identity
	key   crypto.Signer
	chain []*x509.Certificate
}

// newAgent issues an agent certificate from ca and registers it in the directory.
func (h *harness) newAgent(ca *pki.CA, node string, register bool) agent {
	h.t.Helper()
	return h.newAgentAt(ca, "bench", node, register)
}

// newAgentAt is newAgent at another site.
func (h *harness) newAgentAt(ca *pki.CA, site, node string, register bool) agent {
	h.t.Helper()
	id := &agentv1.Identity{Fleet: "lab", Site: site, Node: node}
	key, err := pki.NewKey()
	if err != nil {
		h.t.Fatal(err)
	}
	der, err := pki.NewCSR(key, id)
	if err != nil {
		h.t.Fatal(err)
	}
	csr, _, _, err := pki.ParseCSR(der)
	if err != nil {
		h.t.Fatal(err)
	}
	leaf, err := ca.IssueAgent(csr, time.Hour, time.Now())
	if err != nil {
		h.t.Fatal(err)
	}
	a := agent{id: id, key: key, chain: ca.ChainFor(leaf)}
	if register {
		fp, _ := pki.Fingerprint(key.Public())
		h.dir.set(id, fp, false)
	}
	return a
}

// dial opens a tunnel and returns the HTTP status of the upgrade response.
func (h *harness) dial(ctx context.Context, a *agent, subprotocols ...string) (*websocket.Conn, int, error) {
	if len(subprotocols) == 0 {
		subprotocols = []string{protocol.ID}
	}
	cfg := &tls.Config{RootCAs: h.roots, MinVersion: tls.VersionTLS12, ServerName: "127.0.0.1"}
	if a != nil {
		var raw [][]byte
		for _, c := range a.chain {
			raw = append(raw, c.Raw)
		}
		cfg.Certificates = []tls.Certificate{{Certificate: raw, PrivateKey: a.key, Leaf: a.chain[0]}}
	}
	hc := &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}}
	ws, resp, err := websocket.Dial(ctx, strings.Replace(h.srv.URL, "https://", "wss://", 1)+Path, &websocket.DialOptions{
		HTTPClient: hc, Subprotocols: subprotocols, CompressionMode: websocket.CompressionNoContextTakeover,
	})
	code := 0
	if resp != nil {
		code = resp.StatusCode
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
	}
	return ws, code, err
}

type client struct {
	ws  *websocket.Conn
	seq uint64
	id  *agentv1.Identity
}

func (c *client) send(ctx context.Context, t *testing.T, f *agentv1.Frame) {
	t.Helper()
	c.seq++
	f.Seq = c.seq
	if f.Origin == nil {
		f.Origin = c.id
	}
	data, err := proto.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	if err = c.ws.Write(ctx, websocket.MessageBinary, data); err != nil {
		t.Fatal(err)
	}
}

func (c *client) recv(ctx context.Context) (*agentv1.Frame, error) {
	_, data, err := c.ws.Read(ctx)
	if err != nil {
		return nil, err
	}
	f := &agentv1.Frame{}
	return f, proto.Unmarshal(data, f)
}

func hello() *agentv1.Frame {
	return &agentv1.Frame{Body: &agentv1.Frame_Hello{Hello: &agentv1.Hello{Mode: nodeMode, AgentVersion: "test", ProtocolVersions: protocol.Supported()}}}
}

// connect dials and completes the handshake.
func (h *harness) connect(ctx context.Context, a agent) *client {
	h.t.Helper()
	ws, _, err := h.dial(ctx, &a)
	if err != nil {
		h.t.Fatalf("dial: %v", err)
	}
	c := &client{ws: ws, id: a.id}
	c.send(ctx, h.t, hello())
	ack, err := c.recv(ctx)
	if err != nil || ack.GetHelloAck().GetProtocolVersion() != protocol.ID || ack.GetHelloAck().GetSessionId() == "" {
		h.t.Fatalf("hello ack: %v %v", ack, err)
	}
	return c
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTunnelLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newHarness(t, time.Minute)
	a := h.newAgent(h.ca, "pi-1", true)
	c := h.connect(ctx, a)
	waitFor(t, func() bool { return h.gw.Connections() == 1 })

	// Every frame after Hello reaches the handler, heartbeats included (they
	// carry the state hash).
	c.send(ctx, t, &agentv1.Frame{Body: &agentv1.Frame_Heartbeat{Heartbeat: &agentv1.Heartbeat{Generation: 1}}})
	c.send(ctx, t, &agentv1.Frame{Body: &agentv1.Frame_Ack{Ack: &agentv1.Ack{Seq: 1}}})
	for _, want := range []string{"heartbeat", "ack"} {
		select {
		case f := <-h.frames:
			if (want == "heartbeat" && f.GetHeartbeat() == nil) || (want == "ack" && f.GetAck() == nil) {
				t.Fatalf("got %v, want a %s", f, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s not delivered", want)
		}
	}

	// The hub can send to the agent; frames carry the agent's identity.
	if err := h.gw.Send(ctx, a.id, &agentv1.Frame{Body: &agentv1.Frame_Ack{Ack: &agentv1.Ack{Seq: 2}}}); err != nil {
		t.Fatal(err)
	}
	f, err := c.recv(ctx)
	if err != nil || f.GetAck().GetSeq() != 2 || f.GetSeq() != 2 || !sameIdentity(f.GetOrigin(), a.id) {
		t.Fatalf("hub→agent frame: %v %v", f, err)
	}
	if err = h.gw.Send(ctx, &agentv1.Identity{Fleet: "lab", Site: "bench", Node: "nobody"}, &agentv1.Frame{}); !errors.Is(err, ErrNotConnected) {
		t.Fatalf("send to unknown: %v", err)
	}
	if !h.gw.Connected(a.id) || h.gw.Connected(&agentv1.Identity{Fleet: "lab", Site: "bench", Node: "nobody"}) {
		t.Fatal("Connected is wrong")
	}
	if agents := h.gw.Agents(); len(agents) != 1 || !sameIdentity(agents[0].Identity, a.id) {
		t.Fatalf("Agents = %v", agents)
	}

	_ = c.ws.Close(websocket.StatusNormalClosure, "bye")
	select {
	case <-h.events.done:
	case <-time.After(5 * time.Second):
		t.Fatal("no disconnect event")
	}
	waitFor(t, func() bool { return h.gw.Connections() == 0 })
}

func TestTunnelRefusals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newHarness(t, time.Minute)

	otherRoot, err := pki.NewRootCA("other", pki.RootValidity, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	otherCA, err := otherRoot.NewIntermediate("other-inter", pki.IntermediateValidity, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	foreign := h.newAgent(otherCA, "foreign", true)
	unregistered := h.newAgent(h.ca, "unknown", false)
	superseded := h.newAgent(h.ca, "renewed", true)
	h.dir.set(superseded.id, strings.Repeat("0", 64), false) // the hub holds a newer key
	revoked := h.newAgent(h.ca, "revoked", true)
	fp, _ := pki.Fingerprint(revoked.key.Public())
	h.dir.set(revoked.id, fp, true)

	for name, a := range map[string]*agent{
		"no certificate": nil, "foreign CA": &foreign, "unknown agent": &unregistered,
		"superseded key": &superseded, "revoked": &revoked,
	} {
		_, code, dialErr := h.dial(ctx, a)
		if dialErr == nil || code != http.StatusForbidden {
			t.Errorf("%s: err=%v status=%d", name, dialErr, code)
		}
	}

	good := h.newAgent(h.ca, "good", true)
	// Wrong subprotocol.
	ws, _, err := h.dial(ctx, &good, "something-else")
	if err != nil {
		t.Fatalf("dial with another subprotocol: %v", err)
	}
	if _, _, readErr := ws.Read(ctx); websocket.CloseStatus(readErr) != websocket.StatusPolicyViolation {
		t.Errorf("wrong subprotocol: %v", readErr)
	}
	// First frame isn't Hello.
	ws, _, err = h.dial(ctx, &good)
	if err != nil {
		t.Fatal(err)
	}
	c := &client{ws: ws, id: good.id}
	c.send(ctx, t, &agentv1.Frame{Body: &agentv1.Frame_Ack{Ack: &agentv1.Ack{Seq: 1}}})
	if _, err = c.recv(ctx); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Errorf("no hello: %v", err)
	}
	// A frame claiming another agent's identity closes the tunnel.
	c = h.connect(ctx, good)
	c.send(ctx, t, &agentv1.Frame{
		Origin: &agentv1.Identity{Fleet: "lab", Site: "bench", Node: "someone-else"},
		Body:   &agentv1.Frame_Ack{Ack: &agentv1.Ack{Seq: 1}},
	})
	if _, err = c.recv(ctx); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Errorf("spoofed origin: %v", err)
	}
	select {
	case f := <-h.frames:
		t.Fatalf("spoofed frame delivered: %v", f)
	default:
	}
}

func TestTunnelReplacedAndRevalidated(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newHarness(t, time.Minute)
	a := h.newAgent(h.ca, "pi-1", true)
	first := h.connect(ctx, a)
	second := h.connect(ctx, a)
	if _, err := first.recv(ctx); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("older connection not replaced: %v", err)
	}
	waitFor(t, func() bool { return h.gw.Connections() == 1 })

	// Revoke the agent: re-validation closes the live tunnel.
	fp, _ := pki.Fingerprint(a.key.Public())
	h.dir.set(a.id, fp, true)
	h.gw.Revalidate(ctx)
	if _, err := second.recv(ctx); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("revoked tunnel not closed: %v", err)
	}
	waitFor(t, func() bool { return h.gw.Connections() == 0 })

	// Run stops with its context.
	runCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := h.gw.Run(runCtx); err != nil {
		t.Fatal(err)
	}
}

func TestEvictedWhenAgentMovesReplica(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newHarness(t, time.Minute)
	a := h.newAgent(h.ca, "pi-1", true)
	c := h.connect(ctx, a)
	waitFor(t, func() bool { return h.gw.Connections() == 1 })
	h.events.mu.Lock()
	own := h.events.sessions[0]
	h.events.mu.Unlock()

	h.gw.Evict(a.id, own)                                                                            // our own connect event echoed back: kept
	h.gw.Evict(&agentv1.Identity{Fleet: a.id.GetFleet(), Site: a.id.GetSite(), Node: "other"}, "s9") // not held here: ignored
	time.Sleep(50 * time.Millisecond)
	if h.gw.Connections() != 1 {
		t.Fatal("evicted for its own session or another agent")
	}

	h.gw.Evict(a.id, "session-on-another-replica")
	if _, err := c.recv(ctx); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("stale tunnel not closed: %v", err)
	}
	select {
	case reason := <-h.events.done:
		if !strings.Contains(reason, "another gateway replica") {
			t.Fatalf("closed for %q", reason)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no disconnect event")
	}
}

func TestDeadConnectionDetected(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newHarness(t, 50*time.Millisecond)
	a := h.newAgent(h.ca, "pi-1", true)
	h.connect(ctx, a) // never reads again, so pongs are never sent
	select {
	case reason := <-h.events.done:
		if !strings.Contains(reason, "missed pongs") {
			t.Fatalf("closed for %q", reason)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("dead connection not detected")
	}
}

func TestLogEvents(t *testing.T) {
	t.Parallel()
	l := LogEvents{Logger: newDiscardLogger()}
	c := Conn{Identity: &agentv1.Identity{Fleet: "f", Site: "s", Node: "n"}, Since: time.Now()}
	l.Connected(context.Background(), c)
	l.Disconnected(context.Background(), c, "bye")
	if closeReason(nil) != "closed" || len(closeReason(errors.New(strings.Repeat("x", 300)))) != 100 {
		t.Fatal("close reason")
	}
}

func newDiscardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

func TestTunnelHandshakeAndFrameRules(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newHarness(t, time.Minute)
	a := h.newAgent(h.ca, "pi-1", true)

	expectPolicyClose := func(name string, c *client) {
		t.Helper()
		if _, err := c.recv(ctx); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Hello claiming the wrong mode for the certificate.
	ws, _, err := h.dial(ctx, &a)
	if err != nil {
		t.Fatal(err)
	}
	c := &client{ws: ws, id: a.id}
	c.send(ctx, t, &agentv1.Frame{Body: &agentv1.Frame_Hello{Hello: &agentv1.Hello{
		Mode: agentv1.AgentMode_AGENT_MODE_CLUSTER, ProtocolVersions: protocol.Supported(),
	}}})
	expectPolicyClose("wrong mode", c)

	// No protocol in common.
	ws, _, err = h.dial(ctx, &a)
	if err != nil {
		t.Fatal(err)
	}
	c = &client{ws: ws, id: a.id}
	c.send(ctx, t, &agentv1.Frame{Body: &agentv1.Frame_Hello{Hello: &agentv1.Hello{Mode: nodeMode, ProtocolVersions: []string{"blueprint.agent.v9"}}}})
	expectPolicyClose("no common protocol", c)

	// Text messages are refused after the handshake.
	c = h.connect(ctx, a)
	if err = c.ws.Write(ctx, websocket.MessageText, []byte("hi")); err != nil {
		t.Fatal(err)
	}
	if _, err = c.recv(ctx); err == nil {
		t.Error("text message accepted")
	}
}

func TestDirectoryErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newHarness(t, time.Minute)
	a := h.newAgent(h.ca, "pi-1", true)
	c := h.connect(ctx, a)
	waitFor(t, func() bool { return h.gw.Connections() == 1 })

	// Database down: new tunnels are refused (fail closed) ...
	h.dir.mu.Lock()
	h.dir.err = errors.New("database unavailable")
	h.dir.mu.Unlock()
	b := h.newAgent(h.ca, "pi-2", false)
	if _, code, err := h.dial(ctx, &b); err == nil || code != http.StatusForbidden {
		t.Fatalf("connect while the directory is down: %v %d", err, code)
	}
	// ... but open tunnels are kept rather than dropping the whole fleet.
	h.gw.Revalidate(ctx)
	if h.gw.Connections() != 1 {
		t.Fatal("tunnel dropped on a directory error")
	}
	_ = c.ws.CloseNow()
}

func TestCloseAllShutsDown(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newHarness(t, time.Minute)
	a := h.newAgent(h.ca, "pi-1", true)
	c := h.connect(ctx, a)
	waitFor(t, func() bool { return h.gw.Connections() == 1 })
	go h.gw.CloseAll(5 * time.Second)
	if _, err := c.recv(ctx); websocket.CloseStatus(err) != websocket.StatusGoingAway {
		t.Fatalf("shutdown close: %v", err)
	}
	waitFor(t, func() bool { return h.gw.Connections() == 0 })
	// New tunnels are refused once shutdown has started.
	if _, code, err := h.dial(ctx, &a); err == nil || code != http.StatusServiceUnavailable {
		t.Fatalf("connect during shutdown: %v %d", err, code)
	}
}

func TestRateLimitClosesTunnel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// Rate 1/s with no burst and a 1s heartbeat (pauses of up to 500ms):
	// the second frame would need a 1s pause, so the tunnel is closed.
	// (Within maxPause, the gateway only slows the agent: see below.)
	h := newHarness(t, time.Second, func(c *Config) { c.FrameRate, c.FrameBurst = 1, 1 })
	a := h.newAgent(h.ca, "pi-1", true)
	c := h.connect(ctx, a)
	for range 3 {
		c.send(ctx, t, &agentv1.Frame{Body: &agentv1.Frame_Ack{Ack: &agentv1.Ack{Seq: 1}}})
	}
	for { // read (completing the close handshake) until the hub closes
		if _, err := c.recv(ctx); err != nil {
			if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
				t.Fatalf("close status: %v", err)
			}
			break
		}
	}
	select {
	case reason := <-h.events.done:
		if !strings.Contains(reason, "rate limit") {
			t.Fatalf("closed for %q", reason)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("flooding agent not closed")
	}
}

func TestFullFrameQueueDropsFrames(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	release := make(chan struct{})
	h := newHarness(t, time.Minute, func(c *Config) {
		c.FrameQueue = 1
		c.OnFrame = func(context.Context, Conn, *agentv1.Frame) { <-release } // a stuck handler
	})
	a := h.newAgent(h.ca, "pi-1", true)
	c := h.connect(ctx, a)
	for range 10 {
		c.send(ctx, t, &agentv1.Frame{Body: &agentv1.Frame_Ack{Ack: &agentv1.Ack{Seq: 1}}})
	}
	// The read loop keeps reading (no back-pressure on pongs); extra frames are dropped.
	waitFor(t, func() bool { return h.gw.DroppedFrames() >= 8 })
	if h.gw.Connections() != 1 {
		t.Fatal("tunnel closed although only the handler was slow")
	}
	close(release)
}

func TestRateLimitPausesInsteadOfClosing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newHarness(t, time.Minute, func(c *Config) { c.FrameRate, c.FrameBurst = 20, 2 })
	a := h.newAgent(h.ca, "pi-1", true)
	c := h.connect(ctx, a)
	start := time.Now()
	for range 8 {
		c.send(ctx, t, &agentv1.Frame{Body: &agentv1.Frame_Ack{Ack: &agentv1.Ack{Seq: 1}}})
	}
	for range 8 { // all delivered, paced at 20/s after the burst of 2
		select {
		case <-h.frames:
		case <-time.After(5 * time.Second):
			t.Fatal("frame not delivered")
		}
	}
	if d := time.Since(start); d < 250*time.Millisecond {
		t.Fatalf("8 frames at 20/s (burst 2) took only %v", d)
	}
	if h.gw.Connections() != 1 {
		t.Fatal("a briefly busy agent was disconnected")
	}
}

func TestBucket(t *testing.T) {
	t.Parallel()
	now := time.Unix(0, 0)
	b := newBucket(2, 4, now)
	for i := range 4 {
		if d := b.wait(1, now); d != 0 {
			t.Fatalf("frame %d within the burst paused %v", i, d)
		}
	}
	if d := b.wait(1, now); d != 500*time.Millisecond {
		t.Fatalf("beyond the burst: pause %v, want 500ms", d)
	}
	if d := b.wait(1, now.Add(time.Second)); d != 0 { // refilled at 2/s, debt repaid
		t.Fatalf("after a second: pause %v", d)
	}
	if d := newBucket(0, 0, now).wait(1e9, now); d != 0 {
		t.Fatal("rate 0 should be unlimited")
	}
}

func TestBusyTunnelNotDeclaredDead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newHarness(t, 50*time.Millisecond)
	a := h.newAgent(h.ca, "pi-1", true)
	c := h.connect(ctx, a) // never reads again, so pongs are never sent
	// While frames keep arriving, missed pongs don't count: the agent is
	// alive, its pongs are just queued behind data.
	end := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(end) {
		c.send(ctx, t, &agentv1.Frame{Body: &agentv1.Frame_Ack{Ack: &agentv1.Ack{Seq: 1}}})
		<-h.frames
		time.Sleep(20 * time.Millisecond)
	}
	if h.gw.Connections() != 1 {
		t.Fatal("a tunnel still sending frames was declared dead")
	}
	// Once it goes quiet as well, it is dead.
	select {
	case reason := <-h.events.done:
		if !strings.Contains(reason, "missed pongs") {
			t.Fatalf("closed for %q", reason)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("silent tunnel not detected")
	}
}
