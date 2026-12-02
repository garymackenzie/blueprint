package gateway

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	relayv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/relay/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/pki"
	"github.com/garymackenzie/blueprint/internal/protocol"
	"github.com/garymackenzie/blueprint/internal/protocol/relaymux"
)

// testRelay is a minimal site relay: a relay tunnel and its multiplexer.
type testRelay struct {
	ws     *websocket.Conn
	mux    *relaymux.Mux
	ack    *relayv1.RelayHelloAck
	sendMu sync.Mutex
	done   chan struct{} // the relay tunnel ended

	mu    sync.Mutex
	auth  map[uint32]string // stream → identity the hub authenticated
	trust agentv1.RelayTrust
}

func (h *harness) tlsConfig(a *agent) *tls.Config {
	cfg := &tls.Config{RootCAs: h.roots, MinVersion: tls.VersionTLS12, ServerName: "127.0.0.1"}
	if a != nil {
		var raw [][]byte
		for _, c := range a.chain {
			raw = append(raw, c.Raw)
		}
		cfg.Certificates = []tls.Certificate{{Certificate: raw, PrivateKey: a.key, Leaf: a.chain[0]}}
	}
	return cfg
}

// openRelay opens a relay tunnel as a and completes the relay handshake.
func (h *harness) openRelay(ctx context.Context, a agent) (*testRelay, int, error) {
	hc := &http.Client{Transport: &http.Transport{TLSClientConfig: h.tlsConfig(&a)}}
	ws, resp, err := websocket.Dial(ctx, strings.Replace(h.srv.URL, "https://", "wss://", 1)+RelayPath, &websocket.DialOptions{
		HTTPClient: hc, Subprotocols: []string{protocol.RelayID},
	})
	code := 0
	if resp != nil {
		code = resp.StatusCode
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
	}
	if err != nil {
		return nil, code, err
	}
	ws.SetReadLimit(relayReadLimit)
	r := &testRelay{ws: ws, done: make(chan struct{}), auth: map[uint32]string{}}
	if err = r.send(ctx, &relayv1.RelayFrame{Body: &relayv1.RelayFrame_Hello{Hello: &relayv1.RelayHello{
		ProtocolVersions: protocol.RelaySupported(), AgentVersion: "test",
	}}}); err != nil {
		return nil, code, err
	}
	f, err := r.read(ctx)
	if err != nil {
		return nil, code, err
	}
	if r.ack = f.GetHelloAck(); r.ack == nil {
		return nil, code, errors.New("no RelayHelloAck")
	}
	r.trust = r.ack.GetTrust()
	r.mux = relaymux.New(context.WithoutCancel(ctx), relaymux.Config{Send: r.send, Window: r.ack.GetInitialWindow(), Opener: true})
	go func() {
		defer close(r.done)
		defer r.mux.Close(nil)
		for {
			f, err := r.read(context.WithoutCancel(ctx))
			if err != nil {
				return
			}
			if a := f.GetAuthenticated(); a != nil {
				r.mu.Lock()
				r.auth[a.GetStreamId()] = identityKey(a.GetIdentity())
				r.mu.Unlock()
				continue
			}
			if tu := f.GetTrust(); tu != nil {
				r.mu.Lock()
				r.trust = tu.GetTrust()
				r.mu.Unlock()
				continue
			}
			if r.mux.Deliver(f) != nil { //nolint:contextcheck // the mux uses the tunnel's context
				return
			}
		}
	}()
	return r, code, nil
}

func (r *testRelay) send(ctx context.Context, f *relayv1.RelayFrame) error {
	data, err := proto.Marshal(f)
	if err != nil {
		return err
	}
	r.sendMu.Lock()
	defer r.sendMu.Unlock()
	return r.ws.Write(ctx, websocket.MessageBinary, data)
}

func (r *testRelay) read(ctx context.Context) (*relayv1.RelayFrame, error) {
	_, data, err := r.ws.Read(ctx)
	if err != nil {
		return nil, err
	}
	f := &relayv1.RelayFrame{}
	return f, proto.Unmarshal(data, f)
}

func (r *testRelay) authenticated(stream uint32) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.auth[stream]
}

// dialThrough opens agent a's own tunnel through the relay (blind mode):
// TLS to the hub inside a stream. It returns the HTTP status too.
func (r *testRelay) dialThrough(ctx context.Context, h *harness, a agent) (*client, *relaymux.Stream, int, error) {
	s, err := r.mux.Open(ctx, &relayv1.Open{LanRemote: "10.0.0.9:50000"})
	if err != nil {
		return nil, nil, 0, err
	}
	tr := &http.Transport{
		TLSClientConfig: h.tlsConfig(&a),
		DialContext:     func(context.Context, string, string) (net.Conn, error) { return s, nil },
	}
	ws, resp, err := websocket.Dial(ctx, "wss://127.0.0.1"+Path, &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: tr}, Subprotocols: []string{protocol.ID},
	})
	code := 0
	if resp != nil {
		code = resp.StatusCode
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
	}
	if err != nil {
		return nil, s, code, err
	}
	c := &client{ws: ws, id: a.id}
	c.send(ctx, h.t, hello())
	ack, err := c.recv(ctx)
	if err != nil || ack.GetHelloAck() == nil {
		return nil, s, code, errors.New("no HelloAck through the relay")
	}
	return c, s, code, nil
}

func (h *harness) conn(id *agentv1.Identity) (Conn, bool) {
	for _, c := range h.gw.Agents() {
		if sameIdentity(c.Identity, id) {
			return c, true
		}
	}
	return Conn{}, false
}

func TestRelayedTunnel(t *testing.T) {
	t.Parallel()
	h := newHarness(t, time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	relayAgent, node := h.newAgent(h.ca, "relay", true), h.newAgent(h.ca, "n1", true)
	r, _, err := h.openRelay(ctx, relayAgent)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return h.gw.RelayTunnels() == 1 })
	if r.ack.GetTrust() != agentv1.RelayTrust_RELAY_TRUST_BLIND {
		t.Fatalf("relay granted %v without a trust policy", r.ack.GetTrust())
	}
	c, s, _, err := r.dialThrough(ctx, h, node)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { _, ok := h.conn(node.id); return ok })
	info, _ := h.conn(node.id)
	if !sameIdentity(info.Via, relayAgent.id) || info.ViaSession == "" || !strings.Contains(info.Remote, "10.0.0.9:50000") {
		t.Fatalf("relayed conn = %+v, want via %s", info, identityKey(relayAgent.id))
	}
	if h.gw.RelayedTunnels() != 1 || h.gw.Connections() != 1 {
		t.Fatalf("relayed %d of %d tunnels, want 1 of 1", h.gw.RelayedTunnels(), h.gw.Connections())
	}
	waitFor(t, func() bool { return r.authenticated(s.ID()) == identityKey(node.id) })

	// Frames both ways, under the usual rules.
	c.send(ctx, t, &agentv1.Frame{Body: &agentv1.Frame_Heartbeat{Heartbeat: &agentv1.Heartbeat{}}})
	if f := <-h.frames; f.GetHeartbeat() == nil {
		t.Fatalf("frame = %v", f)
	}
	if err = h.gw.Send(ctx, node.id, &agentv1.Frame{Body: &agentv1.Frame_Ack{Ack: &agentv1.Ack{Seq: 1}}}); err != nil {
		t.Fatal(err)
	}
	if f, err := c.recv(ctx); err != nil || f.GetAck() == nil {
		t.Fatalf("frame through relay: %v %v", f, err)
	}

	// The relay going away takes its agents' tunnels with it.
	_ = r.ws.CloseNow()
	waitFor(t, func() bool { return h.gw.Connections() == 0 && h.gw.RelayTunnels() == 0 })
}

func TestRelayRefusals(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	t.Run("relay not registered", func(t *testing.T) {
		h := newHarness(t, time.Second)
		if _, code, err := h.openRelay(ctx, h.newAgent(h.ca, "relay", false)); err == nil || code != http.StatusForbidden {
			t.Fatalf("got %d, %v; want 403", code, err)
		}
	})
	t.Run("relay revoked", func(t *testing.T) {
		h := newHarness(t, time.Second)
		a := h.newAgent(h.ca, "relay", true)
		fp, _ := pki.Fingerprint(a.key.Public())
		h.dir.set(a.id, fp, true)
		if _, code, err := h.openRelay(ctx, a); err == nil || code != http.StatusForbidden {
			t.Fatalf("got %d, %v; want 403", code, err)
		}
	})
	for _, tc := range []struct {
		name  string
		agent func(h *harness) agent
	}{
		{"agent at another site", func(h *harness) agent { return h.newAgentAt(h.ca, "elsewhere", "n1", true) }},
		{"unregistered agent", func(h *harness) agent { return h.newAgent(h.ca, "n1", false) }},
		{"revoked agent", func(h *harness) agent {
			a := h.newAgent(h.ca, "n1", true)
			fp, _ := pki.Fingerprint(a.key.Public())
			h.dir.set(a.id, fp, true)
			return a
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, time.Second)
			r, _, err := h.openRelay(ctx, h.newAgent(h.ca, "relay", true))
			if err != nil {
				t.Fatal(err)
			}
			if _, _, code, err := r.dialThrough(ctx, h, tc.agent(h)); err == nil || code != http.StatusForbidden {
				t.Fatalf("got %d, %v; want 403", code, err)
			}
			if h.gw.Connections() != 0 || h.gw.RelayTunnels() != 1 {
				t.Fatalf("connections %d, relays %d", h.gw.Connections(), h.gw.RelayTunnels())
			}
		})
	}
	t.Run("relay inside a relay", func(t *testing.T) {
		h := newHarness(t, time.Second)
		relayAgent := h.newAgent(h.ca, "relay", true)
		r, _, err := h.openRelay(ctx, relayAgent)
		if err != nil {
			t.Fatal(err)
		}
		s, err := r.mux.Open(ctx, &relayv1.Open{})
		if err != nil {
			t.Fatal(err)
		}
		tr := &http.Transport{TLSClientConfig: h.tlsConfig(&relayAgent), DialContext: func(context.Context, string, string) (net.Conn, error) { return s, nil }}
		_, resp, err := websocket.Dial(ctx, "wss://127.0.0.1"+RelayPath, &websocket.DialOptions{HTTPClient: &http.Client{Transport: tr}, Subprotocols: []string{protocol.RelayID}})
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
			t.Fatalf("nested relay: %v %v", resp, err)
		}
	})
	t.Run("a blind relay may not vouch", func(t *testing.T) {
		h := newHarness(t, time.Second)
		node := h.newAgent(h.ca, "n1", true)
		r, _, err := h.openRelay(ctx, h.newAgent(h.ca, "relay", true))
		if err != nil {
			t.Fatal(err)
		}
		fp, _ := pki.Fingerprint(node.key.Public())
		if _, err = r.mux.Open(ctx, &relayv1.Open{Vouch: &relayv1.Vouch{Identity: node.id, Mode: nodeMode, KeyFingerprint: fp}}); err != nil {
			t.Fatal(err)
		}
		select {
		case <-r.done:
		case <-ctx.Done():
			t.Fatal("vouching relay not disconnected")
		}
		if h.gw.Connections() != 0 {
			t.Fatal("vouched agent connected")
		}
	})
}

func TestRelayRevalidation(t *testing.T) {
	t.Parallel()
	h := newHarness(t, time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	relayAgent, n1, n2 := h.newAgent(h.ca, "relay", true), h.newAgent(h.ca, "n1", true), h.newAgent(h.ca, "n2", true)
	r, _, err := h.openRelay(ctx, relayAgent)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []agent{n1, n2} {
		c, _, _, err := r.dialThrough(ctx, h, n)
		if err != nil {
			t.Fatal(err)
		}
		go func() { // answer the close handshake, as an agent does
			for {
				if _, err := c.recv(context.WithoutCancel(ctx)); err != nil {
					return
				}
			}
		}()
	}
	waitFor(t, func() bool { return h.gw.Connections() == 2 })

	// A revoked node is cut off behind a healthy relay.
	fp, _ := pki.Fingerprint(n1.key.Public())
	h.dir.set(n1.id, fp, true)
	h.gw.Revalidate(ctx)
	waitFor(t, func() bool { _, ok := h.conn(n1.id); return !ok })
	if _, ok := h.conn(n2.id); !ok || h.gw.RelayTunnels() != 1 {
		t.Fatal("revoking a node closed more than its tunnel")
	}

	// A revoked relay loses its tunnel, and its agents with it.
	fp, _ = pki.Fingerprint(relayAgent.key.Public())
	h.dir.set(relayAgent.id, fp, true)
	h.gw.Revalidate(ctx)
	waitFor(t, func() bool { return h.gw.RelayTunnels() == 0 && h.gw.Connections() == 0 })
}

func TestRelayStreamLimits(t *testing.T) {
	t.Parallel()
	h := newHarness(t, time.Second, func(c *Config) { c.RelayHandshake = 200 * time.Millisecond; c.RelayMaxPending = 1 })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	r, _, err := h.openRelay(ctx, h.newAgent(h.ca, "relay", true))
	if err != nil {
		t.Fatal(err)
	}
	idle, err := r.mux.Open(ctx, &relayv1.Open{}) // never starts TLS
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return h.relayPending() == 1 })
	extra, err := r.mux.Open(ctx, &relayv1.Open{})
	if err != nil {
		t.Fatal(err)
	}
	for name, s := range map[string]*relaymux.Stream{"over the pending limit": extra, "idle past the handshake time": idle} {
		select {
		case <-s.Done():
		case <-ctx.Done():
			t.Fatalf("stream %s not closed", name)
		}
		if s.PeerClose().GetCode() != relayv1.Close_CODE_REFUSED {
			t.Fatalf("stream %s: close %v, want refused", name, s.PeerClose())
		}
	}
	waitFor(t, func() bool { return h.relayPending() == 0 })
	// The relay tunnel itself survives.
	if h.gw.RelayTunnels() != 1 {
		t.Fatal("relay tunnel closed")
	}
}

func (h *harness) relayPending() int {
	h.gw.mu.Lock()
	defer h.gw.mu.Unlock()
	n := 0
	for _, rt := range h.gw.relays {
		n += int(rt.pending.Load())
	}
	return n
}

func TestRelayTunnelsPerSite(t *testing.T) {
	t.Parallel()
	h := newHarness(t, time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	a := h.newAgent(h.ca, "relay-a", true)
	first, _, err := h.openRelay(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := h.openRelay(ctx, a) // the same relay reconnecting
	if err != nil {
		t.Fatal(err)
	}
	<-first.done
	b, c := h.newAgent(h.ca, "relay-b", true), h.newAgent(h.ca, "relay-c", true)
	if _, _, err = h.openRelay(ctx, b); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return h.gw.RelayTunnels() == 2 })
	if _, _, err = h.openRelay(ctx, c); err != nil { // a third at the site: the oldest goes
		t.Fatal(err)
	}
	<-second.done
	waitFor(t, func() bool { return h.gw.RelayTunnels() == 2 })
	other := h.newAgentAt(h.ca, "elsewhere", "relay", true)
	if _, _, err = h.openRelay(ctx, other); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return h.gw.RelayTunnels() == 3 })
}

func TestRelayHandshakeRules(t *testing.T) {
	t.Parallel()
	h := newHarness(t, time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	a := h.newAgent(h.ca, "relay", true)
	for name, first := range map[string]*relayv1.RelayFrame{
		"not a hello":      {Body: &relayv1.RelayFrame_Open{Open: &relayv1.Open{StreamId: 1}}},
		"unknown protocol": {Body: &relayv1.RelayFrame_Hello{Hello: &relayv1.RelayHello{ProtocolVersions: []string{"blueprint.relay.v9"}}}},
	} {
		hc := &http.Client{Transport: &http.Transport{TLSClientConfig: h.tlsConfig(&a)}}
		ws, resp, err := websocket.Dial(ctx, strings.Replace(h.srv.URL, "https://", "wss://", 1)+RelayPath, &websocket.DialOptions{HTTPClient: hc, Subprotocols: []string{protocol.RelayID}})
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if err != nil {
			t.Fatal(err)
		}
		data, _ := proto.Marshal(first)
		if err = ws.Write(ctx, websocket.MessageBinary, data); err != nil {
			t.Fatal(err)
		}
		if _, _, err = ws.Read(ctx); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
			t.Fatalf("%s: %v, want a policy violation close", name, err)
		}
	}
	// A relay that sends a hub-only frame after the handshake is cut off.
	r, _, err := h.openRelay(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	if err = r.send(ctx, &relayv1.RelayFrame{Body: &relayv1.RelayFrame_Trust{Trust: &relayv1.TrustUpdate{}}}); err != nil {
		t.Fatal(err)
	}
	<-r.done
}

func TestRelayShutdown(t *testing.T) {
	t.Parallel()
	h := newHarness(t, time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	r, _, err := h.openRelay(ctx, h.newAgent(h.ca, "relay", true))
	if err != nil {
		t.Fatal(err)
	}
	h.gw.CloseAll(2 * time.Second)
	<-r.done
	if _, code, err := h.openRelay(ctx, h.newAgent(h.ca, "relay2", true)); err == nil || code != http.StatusServiceUnavailable {
		t.Fatalf("relay during shutdown: %d %v", code, err)
	}
}

func TestRelayPolicyHooks(t *testing.T) {
	t.Parallel()
	var (
		mu     sync.Mutex
		events []string
	)
	h := newHarness(t, time.Second, func(c *Config) {
		c.AllowRelay = func(_ context.Context, conn Conn) error {
			if conn.Identity.GetNode() == "not-the-relay" {
				return errors.New("not assigned")
			}
			return nil
		}
		c.OnRelay = func(_ context.Context, conn Conn, up bool) {
			mu.Lock()
			defer mu.Unlock()
			state := "down"
			if up {
				state = "up"
			}
			events = append(events, conn.Identity.GetNode()+" "+state)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if _, code, err := h.openRelay(ctx, h.newAgent(h.ca, "not-the-relay", true)); err == nil || code != http.StatusForbidden {
		t.Fatalf("refused relay: %d %v", code, err)
	}
	r, _, err := h.openRelay(ctx, h.newAgent(h.ca, "relay", true))
	if err != nil {
		t.Fatal(err)
	}
	// The relay tunnel registers just after its RelayHelloAck is sent.
	waitFor(t, func() bool { return len(h.gw.Relays()) == 1 })
	if conns := h.gw.Relays(); conns[0].Identity.GetNode() != "relay" {
		t.Fatalf("relays = %v", conns)
	}
	_ = r.ws.CloseNow()
	waitFor(t, func() bool { mu.Lock(); defer mu.Unlock(); return len(events) == 2 })
	mu.Lock()
	defer mu.Unlock()
	if events[0] != "relay up" || events[1] != "relay down" {
		t.Fatalf("events = %v", events)
	}
}
