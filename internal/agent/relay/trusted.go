package relay

import (
	"bufio"
	"context"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	relayv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/relay/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/pki"
	"github.com/garymackenzie/blueprint/internal/protocol"
	"github.com/garymackenzie/blueprint/internal/protocol/relaymux"
)

// Trusted mode on the relay (ADR-0019 §3): when the hub trusts this relay
// (a cluster agent, the site's relay, its fleet set to trusted), node
// agents complete TLS with the relay itself. The relay serves an endorsed
// certificate, checks each node's certificate (TLS client authentication
// proves the node holds its key), and vouches for it to the hub. It checks
// every frame's origin against the certificate and forwards hub frames,
// action envelopes included, unchanged for the node to verify.

const (
	servingValidity = time.Hour
	servingRenew    = 10 * time.Minute // renew a serving certificate this long before it expires
	trustedHello    = 10 * time.Second
	maxTunnelFrame  = 4 << 20
	// refusalMemory is how long the relay remembers that the hub refused
	// an agent as revoked, so it doesn't keep asking.
	refusalMemory = time.Minute
)

// trustState is the relay's trusted-mode state.
type trustState struct {
	mu      sync.Mutex
	serving *tls.Certificate
	forCert []byte               // the agent certificate it was endorsed by
	refused map[string]time.Time // agent key fingerprint → when the hub said revoked
}

// servingCert returns a serving certificate endorsed by the relay's current
// agent certificate, making a new one after a renewal or near expiry.
func (s *Server) servingCert(now time.Time) (*tls.Certificate, *x509.CertPool, error) {
	cr := s.credentials()
	chain := make([]*x509.Certificate, 0, len(cr.Certificate.Certificate))
	for _, der := range cr.Certificate.Certificate {
		c, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, nil, err
		}
		chain = append(chain, c)
	}
	t := &s.trust
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.serving == nil || string(t.forCert) != string(cr.Certificate.Certificate[0]) || now.Add(servingRenew).After(t.serving.Leaf.NotAfter) {
		key, ok := cr.Certificate.PrivateKey.(crypto.Signer)
		if !ok {
			return nil, nil, errors.New("relay key can't sign")
		}
		c, err := pki.NewRelayServingCert(key, chain, servingValidity, now)
		if err != nil {
			return nil, nil, err
		}
		t.serving, t.forCert = &c, cr.Certificate.Certificate[0]
	}
	return t.serving, pki.Anchors(chain), nil
}

func (s *Server) refusedRecently(fp string, now time.Time) bool {
	t := &s.trust
	t.mu.Lock()
	defer t.mu.Unlock()
	at, ok := t.refused[fp]
	if ok && now.Sub(at) > refusalMemory {
		delete(t.refused, fp)
		return false
	}
	return ok
}

func (s *Server) rememberRefusal(fp string, now time.Time) {
	t := &s.trust
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.refused == nil {
		t.refused = map[string]time.Time{}
	}
	t.refused[fp] = now
}

// trustedNode is a node agent the relay authenticated.
type trustedNode struct {
	id   *agentv1.Identity
	mode agentv1.AgentMode
	fp   string
}

// authenticate completes TLS with a node and checks its certificate: a node
// agent of this relay's fleet and site, under the relay's own Blueprint CA.
func (s *Server) authenticate(ctx context.Context, c net.Conn, br *bufio.Reader) (*tls.Conn, trustedNode, error) {
	now := time.Now()
	serving, anchors, err := s.servingCert(now)
	if err != nil {
		return nil, trustedNode{}, err
	}
	tc := tls.Server(&bufConn{Conn: c, r: br}, &tls.Config{
		MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{*serving}, NextProtos: []string{"http/1.1"},
		ClientAuth: tls.RequireAnyClientCert, // verified below, against the Blueprint CA
	})
	hctx, cancel := context.WithTimeout(ctx, trustedHello)
	defer cancel()
	if err = tc.HandshakeContext(hctx); err != nil {
		return nil, trustedNode{}, fmt.Errorf("TLS with the node: %w", err)
	}
	certs := tc.ConnectionState().PeerCertificates
	id, mode, err := pki.VerifyAgent(certs[0], certs[1:], anchors, now)
	if err != nil {
		return tc, trustedNode{}, err
	}
	own := s.credentials().Identity
	if mode != agentv1.AgentMode_AGENT_MODE_NODE || id.GetFleet() != own.GetFleet() || id.GetSite() != own.GetSite() {
		return tc, trustedNode{}, fmt.Errorf("%s is not a node agent of this site", id.String())
	}
	fp, err := pki.Fingerprint(certs[0].PublicKey)
	if err != nil {
		return tc, trustedNode{}, err
	}
	if s.refusedRecently(fp, now) {
		return tc, trustedNode{}, errors.New("the hub refused this agent recently")
	}
	return tc, trustedNode{id: id, mode: mode, fp: fp}, nil
}

// serveTrusted carries an authenticated node agent's tunnel: its WebSocket
// on the LAN, length-prefixed frames on a vouched stream to the hub.
func (s *Server) serveTrusted(ctx context.Context, c net.Conn, br *bufio.Reader, up *upstream) {
	tc, node, err := s.authenticate(ctx, c, br)
	if err != nil {
		s.Log.WarnContext(ctx, "not vouching for a node", "remote", c.RemoteAddr().String(), "err", err)
		if tc != nil {
			_ = tc.Close()
		}
		return
	}
	defer func() { _ = tc.Close() }()
	st, err := up.mux.Open(ctx, &relayv1.Open{LanRemote: c.RemoteAddr().String(), Vouch: &relayv1.Vouch{
		Identity: node.id, Mode: node.mode, KeyFingerprint: node.fp,
	}})
	if err != nil {
		s.Log.WarnContext(ctx, "no stream for a trusted node", "agent", node.id.String(), "err", err)
		return
	}
	defer func() { _ = st.Close() }()
	ln := &oneConn{c: tc, done: make(chan struct{})}
	srv := &http.Server{
		ReadHeaderTimeout: trustedHello,
		ConnState: func(_ net.Conn, cs http.ConnState) {
			if cs == http.StateClosed { // never upgraded: nothing more to serve
				_ = ln.Close()
			}
		},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() { _ = ln.Close() }()
			ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{protocol.ID}, CompressionMode: websocket.CompressionDisabled})
			if err != nil {
				return
			}
			defer func() { _ = ws.CloseNow() }()
			if ws.Subprotocol() != protocol.ID {
				_ = ws.Close(websocket.StatusPolicyViolation, "subprotocol "+protocol.ID+" required")
				return
			}
			ws.SetReadLimit(maxTunnelFrame)
			s.pumpTrusted(context.WithoutCancel(r.Context()), ws, st, node, up)
		}),
	}
	_ = srv.Serve(ln) // returns once the one connection is done
}

// pumpTrusted forwards frames both ways until either side ends.
func (s *Server) pumpTrusted(ctx context.Context, ws *websocket.Conn, st *relaymux.Stream, node trustedNode, up *upstream) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Add(2)
	go func() { defer wg.Done(); defer cancel(); s.hubToNode(ctx, ws, st, node) }()
	go func() { defer wg.Done(); defer cancel(); pingNode(ctx, ws, up.heartbeat()) }()
	defer func() { _ = st.Close() }()
	for { // node → hub, each frame's origin checked against its certificate
		typ, msg, err := ws.Read(ctx)
		if err != nil {
			return
		}
		f := &agentv1.Frame{}
		if typ != websocket.MessageBinary || proto.Unmarshal(msg, f) != nil || !sameAgent(f.GetOrigin(), node.id) {
			s.Log.WarnContext(ctx, "closing a trusted node: frame not from its certificate's identity", "agent", node.id.String())
			_ = ws.Close(websocket.StatusPolicyViolation, "frame origin is not the certificate's identity")
			return
		}
		if err = relaymux.WriteFrame(st, msg); err != nil {
			return
		}
	}
}

// hubToNode forwards the hub's frames to the node unchanged.
func (s *Server) hubToNode(ctx context.Context, ws *websocket.Conn, st *relaymux.Stream, node trustedNode) {
	for {
		msg, err := relaymux.ReadFrame(st, maxTunnelFrame)
		if err != nil {
			s.hubClosed(ctx, ws, st, node)
			return
		}
		if err = ws.Write(ctx, websocket.MessageBinary, msg); err != nil {
			return
		}
	}
}

// pingNode pings the node every interval, as the gateway does for a direct
// tunnel (the node checks it hears from the hub side); it returns after
// silentAfter missed pongs or when ctx ends.
func pingNode(ctx context.Context, ws *websocket.Conn, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	missed := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		pctx, cancel := context.WithTimeout(ctx, interval)
		err := ws.Ping(pctx)
		cancel()
		if err == nil {
			missed = 0
			continue
		}
		if missed++; missed >= silentAfter {
			return
		}
	}
}

// hubClosed tells the node why the hub ended its stream, and remembers a
// revocation.
func (s *Server) hubClosed(ctx context.Context, ws *websocket.Conn, st *relaymux.Stream, node trustedNode) {
	pc := st.PeerClose()
	switch pc.GetCode() {
	case relayv1.Close_CODE_REVOKED:
		s.rememberRefusal(node.fp, time.Now())
		_ = ws.Close(websocket.StatusPolicyViolation, "revoked")
	case relayv1.Close_CODE_TRUST_CHANGED, relayv1.Close_CODE_REFUSED:
		_ = ws.Close(websocket.StatusPolicyViolation, pc.GetReason())
	default:
		_ = ws.Close(websocket.StatusGoingAway, "relay stream ended")
	}
	s.Log.DebugContext(ctx, "trusted node's stream ended", "agent", node.id.String(), "code", pc.GetCode().String())
}

func sameAgent(a, b *agentv1.Identity) bool {
	return a.GetFleet() == b.GetFleet() && a.GetSite() == b.GetSite() && a.GetCluster() == b.GetCluster() && a.GetNode() == b.GetNode()
}

// oneConn is a net.Listener that yields one connection, then waits until
// closed.
type oneConn struct {
	c    net.Conn
	once sync.Once
	gave bool
	done chan struct{}
	mu   sync.Mutex
}

// Accept implements net.Listener.
func (l *oneConn) Accept() (net.Conn, error) {
	l.mu.Lock()
	if !l.gave {
		l.gave = true
		l.mu.Unlock()
		return l.c, nil
	}
	l.mu.Unlock()
	<-l.done
	return nil, net.ErrClosed
}

// Close implements net.Listener.
func (l *oneConn) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

// Addr implements net.Listener.
func (l *oneConn) Addr() net.Addr { return l.c.LocalAddr() }
