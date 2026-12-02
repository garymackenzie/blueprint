package gateway

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	relayv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/relay/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/protocol"
	"github.com/garymackenzie/blueprint/internal/protocol/relaymux"
)

// RelayPath is where site relays open their relay tunnel (ADR-0019).
const RelayPath = "/v1/relay"

// relayReadLimit is the largest relay frame: one Data payload and headers.
const relayReadLimit = relaymux.MaxData + 4<<10

var (
	errRelayed      = errors.New("relay tunnels can't be opened through a relay")
	errOtherSite    = errors.New("agent is not at the relay's site")
	errRelayReplace = errors.New("replaced by a newer relay tunnel")
)

func relayDefaults(cfg *Config) {
	if cfg.RelayMaxStreams <= 0 {
		cfg.RelayMaxStreams = relaymux.DefaultMaxStreams
	}
	if cfg.RelayMaxPending <= 0 {
		cfg.RelayMaxPending = 32
	}
	if cfg.RelayHandshake <= 0 {
		cfg.RelayHandshake = 10 * time.Second
	}
	if cfg.RelayWindow == 0 {
		cfg.RelayWindow = relaymux.DefaultWindow
	}
	if cfg.RelayPerSite <= 0 {
		cfg.RelayPerSite = 2
	}
	registrationDefaults(cfg)
}

// relayTunnel is one site relay's tunnel, carrying its site's agents as
// streams. In blind mode each stream is an agent's own TLS connection,
// served through RelayListener with the same rules as a direct tunnel.
type relayTunnel struct {
	info   Conn
	ws     *websocket.Conn
	mux    *relaymux.Mux
	cancel context.CancelCauseFunc
	keyFP  string

	sendMu   sync.Mutex
	lastRead atomic.Int64 // unix nanoseconds
	pending  atomic.Int32 // streams accepted but not yet authenticated tunnels
	// registering counts open registration streams (ADR-0022).
	registering atomic.Int32
	trust       atomic.Int32 // agentv1.RelayTrust granted to this relay
	evicted     bool         // closing to make room at its site (guarded by Gateway.mu)
}

func (rt *relayTunnel) send(ctx context.Context, f *relayv1.RelayFrame) error {
	data, err := proto.Marshal(f)
	if err != nil {
		return err
	}
	rt.sendMu.Lock()
	defer rt.sendMu.Unlock()
	return rt.ws.Write(ctx, websocket.MessageBinary, data)
}

// RelayListener yields relayed agents' connections (blind streams). The
// tunnel server serves it with the same TLS configuration and handler as
// its own listener, and with ConnContext, so ServeHTTP knows a tunnel is
// relayed.
func (g *Gateway) RelayListener() net.Listener { return g.relayLn }

// ConnContext is the tunnel server's http.Server.ConnContext: it marks
// requests on a relayed connection so ServeHTTP applies the relay rules.
func ConnContext(ctx context.Context, c net.Conn) context.Context {
	if tc, ok := c.(*tls.Conn); ok {
		c = tc.NetConn()
	}
	if rc, ok := c.(*relayConn); ok {
		return context.WithValue(ctx, relayConnKey{}, rc)
	}
	return ctx
}

type relayConnKey struct{}

func relayConnFrom(ctx context.Context) *relayConn {
	rc, _ := ctx.Value(relayConnKey{}).(*relayConn)
	return rc
}

// relayConn is a blind stream on its way to becoming a relayed tunnel.
type relayConn struct {
	*relaymux.Stream
	relay   *relayTunnel
	gw      *Gateway
	settled atomic.Bool // registered as a tunnel, or timed out
	timer   *time.Timer
}

// admit checks the relay rules for an authenticated agent: it must be at
// the relay's fleet and site.
func (rc *relayConn) admit(id *agentv1.Identity) error {
	via := rc.relay.info.Identity
	if id.GetFleet() != via.GetFleet() || id.GetSite() != via.GetSite() {
		return fmt.Errorf("%w: %s through relay %s", errOtherSite, identityKey(id), identityKey(via))
	}
	return nil
}

// describe records the relay in the tunnel's Conn.
func (rc *relayConn) describe(c *Conn) {
	c.Via = rc.relay.info.Identity
	c.ViaSession = rc.relay.info.SessionID
	c.Remote = identityKey(rc.relay.info.Identity) + " " + c.Remote
}

// registered marks the stream as an authenticated tunnel and tells the
// relay who it is.
func (rc *relayConn) registered(ctx context.Context, id *agentv1.Identity) {
	if !rc.settled.CompareAndSwap(false, true) {
		return
	}
	rc.timer.Stop()
	rc.relay.pending.Add(-1)
	_ = rc.relay.send(ctx, &relayv1.RelayFrame{Body: &relayv1.RelayFrame_Authenticated{Authenticated: &relayv1.Authenticated{
		StreamId: rc.ID(), Identity: id,
	}}})
}

// expire closes a stream that didn't become a tunnel in time.
func (rc *relayConn) expire() {
	if !rc.settled.CompareAndSwap(false, true) {
		return
	}
	rc.relay.pending.Add(-1)
	_ = rc.CloseWith(relayv1.Close_CODE_REFUSED, "handshake timeout")
}

// relayListener is a net.Listener fed by relay tunnels.
type relayListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func newRelayListener() *relayListener {
	return &relayListener{conns: make(chan net.Conn), done: make(chan struct{})}
}

// Accept implements net.Listener.
func (l *relayListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

// Close implements net.Listener.
func (l *relayListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

// Addr implements net.Listener.
func (l *relayListener) Addr() net.Addr { return relaymux.Addr("relay") }

// offer hands a stream to the tunnel server, waiting at most wait.
func (l *relayListener) offer(c net.Conn, wait time.Duration) bool {
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case l.conns <- c:
		return true
	case <-l.done:
	case <-t.C:
	}
	return false
}

// ServeRelay accepts a site relay's tunnel (ADR-0019): mutual TLS with the
// relay's own agent certificate under the gateway rule, then RelayFrames.
func (g *Gateway) ServeRelay(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		http.Error(w, "shutting down", http.StatusServiceUnavailable)
		return
	}
	g.active.Add(1)
	g.mu.Unlock()
	defer g.active.Done()
	var (
		id   *agentv1.Identity
		mode agentv1.AgentMode
		fp   string
		err  error
	)
	if relayConnFrom(r.Context()) != nil {
		err = errRelayed
	} else {
		id, mode, fp, err = g.authenticate(r)
	}
	if err == nil && g.cfg.AllowRelay != nil {
		err = g.cfg.AllowRelay(r.Context(), Conn{Identity: id, Mode: mode, Remote: r.RemoteAddr})
	}
	if err != nil {
		g.cfg.Logger.WarnContext(r.Context(), "relay tunnel refused", "remote", r.RemoteAddr, "err", err)
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols:    []string{protocol.RelayID},
		CompressionMode: websocket.CompressionDisabled, // blind streams are ciphertext
	})
	if err != nil {
		g.cfg.Logger.WarnContext(r.Context(), "websocket accept failed", "err", err)
		return
	}
	defer func() { _ = ws.CloseNow() }()
	if ws.Subprotocol() != protocol.RelayID {
		_ = ws.Close(websocket.StatusPolicyViolation, "subprotocol "+protocol.RelayID+" required")
		return
	}
	ws.SetReadLimit(relayReadLimit)
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(r.Context()))
	defer cancel(nil)
	rt := &relayTunnel{ws: ws, cancel: cancel, keyFP: fp, info: Conn{Identity: id, Mode: mode, Remote: r.RemoteAddr, Since: g.cfg.Now()}}
	if err = g.relayHandshake(ctx, rt); err != nil {
		g.cfg.Logger.WarnContext(ctx, "relay handshake failed", "relay", identityKey(id), "err", err)
		_ = ws.Close(websocket.StatusPolicyViolation, "handshake failed")
		return
	}
	rt.mux = relaymux.New(ctx, relaymux.Config{Send: rt.send, Window: g.cfg.RelayWindow, MaxStreams: g.cfg.RelayMaxStreams})
	if !g.registerRelay(rt) {
		_ = ws.Close(websocket.StatusGoingAway, closeReason(errShutdown))
		return
	}
	g.cfg.Logger.InfoContext(ctx, "relay connected", "relay", identityKey(id), "session", rt.info.SessionID, "remote", r.RemoteAddr)
	if g.cfg.OnRelay != nil {
		g.cfg.OnRelay(ctx, rt.info, true)
	}
	reason := g.serveRelay(ctx, rt)
	if g.unregisterRelay(rt) && g.cfg.OnRelay != nil {
		ectx, cancel := context.WithTimeout(context.WithoutCancel(ctx), eventTimeout)
		g.cfg.OnRelay(ectx, rt.info, false)
		cancel()
	}
	g.cfg.Logger.InfoContext(ctx, "relay disconnected", "relay", identityKey(id), "session", rt.info.SessionID, "reason", reason)
}

func (g *Gateway) readRelay(ctx context.Context, rt *relayTunnel) (*relayv1.RelayFrame, error) {
	typ, data, err := rt.ws.Read(ctx)
	if err != nil {
		return nil, err
	}
	if typ != websocket.MessageBinary {
		return nil, fmt.Errorf("%w: text messages are not allowed", errViolation)
	}
	f := &relayv1.RelayFrame{}
	if err = proto.Unmarshal(data, f); err != nil {
		return nil, fmt.Errorf("%w: decoding relay frame: %w", errViolation, err)
	}
	return f, nil
}

func (g *Gateway) relayHandshake(ctx context.Context, rt *relayTunnel) error {
	hctx, cancel := context.WithTimeout(ctx, helloTimeout)
	defer cancel()
	f, err := g.readRelay(hctx, rt)
	if err != nil {
		return err
	}
	hello := f.GetHello()
	if hello == nil {
		return errors.New("first relay frame must be RelayHello")
	}
	chosen, err := protocol.Negotiate(hello.GetProtocolVersions(), protocol.RelaySupported())
	if err != nil {
		return err
	}
	rt.info.SessionID = newSessionID()
	trust := agentv1.RelayTrust_RELAY_TRUST_BLIND
	if g.cfg.RelayTrust != nil && rt.info.Mode == agentv1.AgentMode_AGENT_MODE_CLUSTER {
		trust = g.cfg.RelayTrust(ctx, rt.info)
	}
	rt.trust.Store(int32(trust))
	return rt.send(ctx, &relayv1.RelayFrame{Body: &relayv1.RelayFrame_HelloAck{HelloAck: &relayv1.RelayHelloAck{
		ProtocolVersion:   chosen,
		SessionId:         rt.info.SessionID,
		InitialWindow:     g.cfg.RelayWindow,
		MaxStreams:        uint32(g.cfg.RelayMaxStreams), //nolint:gosec // a small configured limit
		HeartbeatInterval: durationpb.New(g.cfg.Heartbeat),
		Trust:             trust,
		Registration:      g.cfg.Registration != nil,
	}}})
}

func siteKey(id *agentv1.Identity) string { return id.GetFleet() + "/" + id.GetSite() }

// registerRelay records a relay tunnel. A newer tunnel from the same relay
// replaces the older; beyond RelayPerSite tunnels for one site, the oldest
// is closed. It reports false while shutting down.
func (g *Gateway) registerRelay(rt *relayTunnel) bool {
	key := identityKey(rt.info.Identity)
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return false
	}
	var closing []*relayTunnel
	if old := g.relays[key]; old != nil {
		closing = append(closing, old)
	}
	g.relays[key] = rt
	var site []*relayTunnel
	for k, other := range g.relays {
		if k != key && !other.evicted && siteKey(other.info.Identity) == siteKey(rt.info.Identity) {
			site = append(site, other)
		}
	}
	sort.Slice(site, func(i, j int) bool { return site[i].info.Since.Before(site[j].info.Since) })
	for len(site)+1 > g.cfg.RelayPerSite { // unregisterRelay removes them as they end
		site[0].evicted = true
		closing = append(closing, site[0])
		site = site[1:]
	}
	g.mu.Unlock()
	for _, old := range closing {
		old.cancel(errRelayReplace)
	}
	return true
}

// unregisterRelay forgets a relay tunnel; it reports whether it was the
// relay's current one.
func (g *Gateway) unregisterRelay(rt *relayTunnel) bool {
	key := identityKey(rt.info.Identity)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.relays[key] == rt {
		delete(g.relays, key)
		return true
	}
	return false
}

// Relays lists the relay tunnels this replica holds.
func (g *Gateway) Relays() []Conn {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]Conn, 0, len(g.relays))
	for _, rt := range g.relays {
		out = append(out, rt.info)
	}
	return out
}

// relayList returns the relay tunnels; called with g.mu held.
func (g *Gateway) relayList() []*relayTunnel {
	out := make([]*relayTunnel, 0, len(g.relays))
	for _, rt := range g.relays {
		out = append(out, rt)
	}
	return out
}

// serveRelay runs a relay tunnel's read, accept and ping loops until it
// ends, and returns why. Its streams end with it.
func (g *Gateway) serveRelay(ctx context.Context, rt *relayTunnel) string {
	errs := make(chan error, 3)
	busy := func() bool { return g.cfg.Now().Sub(time.Unix(0, rt.lastRead.Load())) < g.cfg.Heartbeat }
	var loops sync.WaitGroup
	loops.Add(2)
	go func() { defer loops.Done(); errs <- g.pingLoop(ctx, rt.ws, busy) }()
	go func() { defer loops.Done(); g.acceptStreams(ctx, rt) }()
	go func() { // reads with a context that is never cancelled (see serve)
		for {
			f, err := g.readRelay(context.WithoutCancel(ctx), rt)
			if err == nil {
				rt.lastRead.Store(g.cfg.Now().UnixNano())
				err = g.deliverRelay(rt, f) //nolint:contextcheck // the mux sends refusals with the tunnel's own context
			}
			if err != nil {
				errs <- err
				return
			}
		}
	}()
	var err error
	select {
	case err = <-errs:
	case <-ctx.Done():
		err = context.Cause(ctx)
	}
	rt.cancel(err)
	rt.mux.Close(fmt.Errorf("relay tunnel closed: %w", err))
	loops.Wait()
	status := websocket.StatusNormalClosure
	switch {
	case errors.Is(err, errShutdown):
		status = websocket.StatusGoingAway
	case errors.Is(err, errViolation) || errors.Is(err, errInvalidated) || errors.Is(err, errRelayReplace):
		status = websocket.StatusPolicyViolation
	}
	if errors.Is(err, errDead) {
		_ = rt.ws.CloseNow()
	} else {
		_ = rt.ws.Close(status, closeReason(err))
	}
	return closeReason(err)
}

// deliverRelay hands a frame from the relay to the multiplexer. Only stream
// frames may come from a relay.
func (g *Gateway) deliverRelay(rt *relayTunnel, f *relayv1.RelayFrame) error {
	switch f.GetBody().(type) {
	case *relayv1.RelayFrame_Open, *relayv1.RelayFrame_Data, *relayv1.RelayFrame_Window, *relayv1.RelayFrame_Close:
	default:
		return fmt.Errorf("%w: relay sent %T", errViolation, f.GetBody())
	}
	if open := f.GetOpen(); open != nil && open.GetVouch() != nil && rt.info.Mode != agentv1.AgentMode_AGENT_MODE_CLUSTER {
		return fmt.Errorf("%w: only a cluster agent relay may vouch", errViolation)
	}
	if open := f.GetOpen(); open != nil && open.GetVouch() != nil && open.GetPurpose() == relayv1.StreamPurpose_STREAM_PURPOSE_REGISTRATION {
		return fmt.Errorf("%w: a registration stream can't be vouched for", errViolation)
	}
	if err := rt.mux.Deliver(f); err != nil {
		return fmt.Errorf("%w: %w", errViolation, err)
	}
	return nil
}

// acceptStreams hands each new stream to the tunnel server, within the
// relay's limits.
func (g *Gateway) acceptStreams(ctx context.Context, rt *relayTunnel) {
	var vouched sync.WaitGroup // vouched and registration streams
	defer vouched.Wait()
	for {
		s, err := rt.mux.Accept(ctx)
		if err != nil {
			return
		}
		switch s.OpenFrame().GetPurpose() {
		case relayv1.StreamPurpose_STREAM_PURPOSE_TUNNEL_UNSPECIFIED:
		case relayv1.StreamPurpose_STREAM_PURPOSE_REGISTRATION:
			vouched.Add(1)
			go func() { // owned by acceptStreams, which waits; ends with the stream or tunnel
				defer vouched.Done()
				g.serveRegistration(ctx, rt, s)
			}()
			continue
		default:
			_ = s.CloseWith(relayv1.Close_CODE_REFUSED, "unknown stream purpose")
			continue
		}
		if int(rt.pending.Load()) >= g.cfg.RelayMaxPending {
			_ = s.CloseWith(relayv1.Close_CODE_REFUSED, "too many streams in their handshake")
			continue
		}
		if s.OpenFrame().GetVouch() != nil {
			vouched.Add(1)
			go func() { // owned by acceptStreams, which waits; ends with the stream or tunnel
				defer vouched.Done()
				g.serveVouched(ctx, rt, s)
			}()
			continue
		}
		rt.pending.Add(1)
		rc := &relayConn{Stream: s, relay: rt, gw: g}
		rc.timer = time.AfterFunc(g.cfg.RelayHandshake, rc.expire)
		if !g.relayLn.offer(rc, time.Second) {
			rc.timer.Stop()
			rc.expire()
		}
	}
}

// revalidateRelays closes relay tunnels whose relay was revoked or whose
// key was superseded. Its streams, and so its agents' tunnels, end with it.
func (g *Gateway) revalidateRelays(ctx context.Context) {
	g.mu.Lock()
	all := g.relayList()
	g.mu.Unlock()
	for _, rt := range all {
		current, revoked, err := g.cfg.Directory.CurrentKey(ctx, rt.info.Identity)
		switch {
		case errors.Is(err, ErrUnknownAgent) || (err == nil && (revoked || current != rt.keyFP)):
			g.cfg.Logger.InfoContext(ctx, "closing relay tunnel", "relay", identityKey(rt.info.Identity), "reason", errInvalidated)
			rt.cancel(errInvalidated)
		case err != nil:
			g.cfg.Logger.WarnContext(ctx, "could not re-validate relay tunnel; keeping it", "relay", identityKey(rt.info.Identity), "err", err)
		}
	}
}

// RelayTunnels returns how many relay tunnels this replica holds.
func (g *Gateway) RelayTunnels() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.relays)
}

// RelayedTunnels returns how many of this replica's agent tunnels arrive
// through a relay.
func (g *Gateway) RelayedTunnels() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, t := range g.conns {
		if t.info.Via != nil {
			n++
		}
	}
	return n
}
