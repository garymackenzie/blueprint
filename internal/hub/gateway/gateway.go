// Package gateway accepts agent tunnels (ADR-0009): WebSocket over mutual TLS,
// one per agent. It authenticates the agent's Blueprint certificate (anchored
// at the Blueprint intermediate), enforces the ADR-0008 gateway rule (current
// key, not revoked), checks that every frame comes from the certificate's
// identity, keeps tunnels alive with pings and re-validates them periodically.
package gateway

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/pki"
	"github.com/garymackenzie/blueprint/internal/protocol"
)

// Path is where agents open their tunnel.
const Path = "/v1/tunnel"

// Limits.
const (
	// DefaultMaxFrame is the default largest frame accepted (Config.MaxFrame).
	DefaultMaxFrame = 4 << 20
	helloTimeout    = 10 * time.Second
	missedPongs     = 3
)

// Errors.
var (
	ErrNotConnected = errors.New("agent is not connected to this gateway")
)

// Directory answers the ADR-0008 gateway rule: the identity's current key
// fingerprint and whether it is revoked (ErrUnknownAgent if there is none).
type Directory interface {
	CurrentKey(ctx context.Context, id *agentv1.Identity) (fingerprint string, revoked bool, err error)
}

// ErrUnknownAgent is returned by a Directory for an identity with no agent.
var ErrUnknownAgent = errors.New("unknown agent")

// Conn describes one connected agent.
type Conn struct {
	Identity  *agentv1.Identity
	Mode      agentv1.AgentMode
	SessionID string
	Remote    string
	Since     time.Time
	Hello     *agentv1.Hello
	// Via is the site relay whose relay tunnel carries this agent's tunnel,
	// and ViaSession that relay tunnel's session; nil for a direct tunnel
	// (ADR-0019).
	Via        *agentv1.Identity
	ViaSession string
	// Vouched is true when the relay authenticated the agent and vouches
	// for it (trusted mode), rather than the agent's own TLS end to end.
	Vouched bool
}

// Events is told about tunnels coming and going (NATS in production).
type Events interface {
	Connected(ctx context.Context, c Conn)
	Disconnected(ctx context.Context, c Conn, reason string)
}

// FrameHandler receives every frame after Hello, heartbeats included (they
// carry the state hash, ADR-0010).
type FrameHandler func(ctx context.Context, c Conn, f *agentv1.Frame)

// Config configures a Gateway.
type Config struct {
	// Anchor is the Blueprint intermediate CA: agent chains must verify to it.
	Anchor    *x509.Certificate
	Directory Directory
	Events    Events
	OnFrame   FrameHandler
	Logger    *slog.Logger
	// Heartbeat is the ping and Heartbeat interval sent to agents (default 30s).
	Heartbeat time.Duration
	// Revalidate is how often open tunnels are re-checked (default 5m).
	Revalidate time.Duration
	// MaxFrame is the largest frame accepted, in bytes (default
	// DefaultMaxFrame). Keep it within what OnFrame can forward (e.g. the
	// NATS max_payload).
	MaxFrame int
	// FrameQueue is how many frames per tunnel may wait for OnFrame (default
	// 64). The read loop never waits for OnFrame, so pongs and close frames
	// are always read; when the queue is full, frames are dropped (state
	// recovers through a resync) and counted in DroppedFrames.
	FrameQueue int
	// Per-tunnel rate limits (frames/s and bytes/s, with bursts). Above them
	// the gateway pauses reading that tunnel, so TCP slows the agent down
	// (a large snapshot just takes longer); only a frame that would need a
	// pause longer than half a heartbeat closes the tunnel with a policy
	// violation (limits far below the agent's frame sizes).
	// Defaults: 100 frames/s (burst 1000), 4 MiB/s (burst 64 MiB); negative
	// disables.
	FrameRate, FrameBurst float64
	ByteRate, ByteBurst   float64
	// Site relays (ADR-0019). RelayMaxStreams bounds the streams on one relay
	// tunnel (default 256), RelayMaxPending those still in their handshake
	// (default 32), RelayHandshake how long a stream may take to become an
	// authenticated tunnel (default 10s), RelayWindow the initial window per
	// stream (default relaymux.DefaultWindow) and RelayPerSite the relay
	// tunnels one site may hold on this replica (default 2, for handovers).
	RelayMaxStreams int
	RelayMaxPending int
	RelayHandshake  time.Duration
	RelayWindow     uint32
	RelayPerSite    int
	// AllowRelay, if set, decides whether an authenticated agent may open a
	// relay tunnel (e.g. only cluster agents and the site's assigned relay).
	AllowRelay func(ctx context.Context, c Conn) error
	// OnRelay, if set, is told when a relay tunnel comes up or goes down.
	OnRelay func(ctx context.Context, c Conn, up bool)
	// RelayTrust, if set, is the trust mode granted to a cluster agent's
	// relay tunnel when it connects (default blind); SetRelayTrust changes
	// it later.
	RelayTrust func(ctx context.Context, c Conn) agentv1.RelayTrust
	// Registration, if set, serves relays' registration streams (ADR-0022):
	// agents' own HTTPS to the registration API, carried blind. Nil tells
	// relays the hub doesn't accept them. RelayMaxRegistration bounds those
	// open at once on one relay tunnel (default 8), apart from the tunnels'
	// handshake budget; RelayRegistrationLifetime bounds how long each may
	// stay open (default 2m).
	Registration              RegistrationBackend
	RelayMaxRegistration      int
	RelayRegistrationLifetime time.Duration
	Now                       func() time.Time
}

// Gateway holds this replica's tunnels.
type Gateway struct {
	cfg   Config
	roots *x509.CertPool

	dropped atomic.Uint64 // frames dropped because a tunnel's queue was full

	mu     sync.Mutex
	conns  map[string]*tunnel      // by identity key
	relays map[string]*relayTunnel // by the relay's identity key
	closed bool                    // shutting down: no new tunnels
	active sync.WaitGroup          // ServeHTTP calls in progress

	relayLn *relayListener
}

// frameConn is what a tunnel runs over: an agent's WebSocket, or a stream
// a trusted relay vouches for (vouchedConn).
type frameConn interface {
	Read(ctx context.Context) (websocket.MessageType, []byte, error)
	Write(ctx context.Context, typ websocket.MessageType, data []byte) error
	Ping(ctx context.Context) error
	Close(code websocket.StatusCode, reason string) error
	CloseNow() error
}

type tunnel struct {
	info   Conn
	ws     frameConn
	cancel context.CancelCauseFunc
	keyFP  string

	frameLimit, byteLimit *bucket
	// Liveness besides pongs (which wait behind data in the TCP stream):
	// when the last frame was read, and whether the read loop is paused by
	// the hub's own back-pressure rather than waiting for the agent.
	lastRead atomic.Int64 // unix nanoseconds
	paused   atomic.Bool

	sendMu sync.Mutex
	seq    uint64
}

// New builds a Gateway.
func New(cfg Config) *Gateway {
	if cfg.Heartbeat <= 0 {
		cfg.Heartbeat = 30 * time.Second
	}
	if cfg.Revalidate <= 0 {
		cfg.Revalidate = 5 * time.Minute
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Events == nil {
		cfg.Events = LogEvents{Logger: cfg.Logger}
	}
	if cfg.OnFrame == nil {
		cfg.OnFrame = func(context.Context, Conn, *agentv1.Frame) {}
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.MaxFrame <= 0 {
		cfg.MaxFrame = DefaultMaxFrame
	}
	if cfg.FrameQueue <= 0 {
		cfg.FrameQueue = 64
	}
	defaults := func(v *float64, d float64) {
		switch {
		case *v == 0:
			*v = d
		case *v < 0:
			*v = 0 // unlimited
		}
	}
	defaults(&cfg.FrameRate, 100)
	defaults(&cfg.FrameBurst, 1000)
	defaults(&cfg.ByteRate, 4<<20)
	defaults(&cfg.ByteBurst, 64<<20)
	relayDefaults(&cfg)
	roots := x509.NewCertPool()
	roots.AddCert(cfg.Anchor)
	return &Gateway{cfg: cfg, roots: roots, conns: map[string]*tunnel{}, relays: map[string]*relayTunnel{}, relayLn: newRelayListener()}
}

func identityKey(id *agentv1.Identity) string {
	return id.GetFleet() + "/" + id.GetSite() + "/" + id.GetCluster() + "/" + id.GetNode()
}

func sameIdentity(a, b *agentv1.Identity) bool { return identityKey(a) == identityKey(b) }

// authenticate applies the gateway rule to the TLS client certificate.
func (g *Gateway) authenticate(r *http.Request) (*agentv1.Identity, agentv1.AgentMode, string, error) {
	none := agentv1.AgentMode_AGENT_MODE_UNSPECIFIED
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return nil, none, "", errors.New("no client certificate")
	}
	certs := r.TLS.PeerCertificates
	id, mode, err := pki.VerifyAgent(certs[0], certs[1:], g.roots, g.cfg.Now())
	if err != nil {
		return nil, none, "", err
	}
	fp, err := pki.Fingerprint(certs[0].PublicKey)
	if err != nil {
		return nil, none, "", err
	}
	current, revoked, err := g.cfg.Directory.CurrentKey(r.Context(), id)
	if err != nil {
		return nil, none, "", err
	}
	if revoked || current != fp {
		return nil, none, "", errors.New("certificate key is not the agent's current key, or the agent is revoked")
	}
	return id, mode, fp, nil
}

// ServeHTTP accepts a tunnel.
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		http.Error(w, "shutting down", http.StatusServiceUnavailable)
		return
	}
	g.active.Add(1)
	g.mu.Unlock()
	defer g.active.Done()
	id, mode, fp, err := g.authenticate(r)
	rc := relayConnFrom(r.Context())
	if err == nil && rc != nil {
		err = rc.admit(id)
	}
	if err != nil {
		g.cfg.Logger.WarnContext(r.Context(), "tunnel refused", "remote", r.RemoteAddr, "err", err)
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols:    []string{protocol.ID},
		CompressionMode: websocket.CompressionNoContextTakeover,
	})
	if err != nil {
		g.cfg.Logger.WarnContext(r.Context(), "websocket accept failed", "err", err)
		return
	}
	defer func() { _ = ws.CloseNow() }()
	if ws.Subprotocol() != protocol.ID {
		_ = ws.Close(websocket.StatusPolicyViolation, "subprotocol "+protocol.ID+" required")
		return
	}
	ws.SetReadLimit(int64(g.cfg.MaxFrame))
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(r.Context()))
	defer cancel(nil)

	t := &tunnel{ws: ws, cancel: cancel, keyFP: fp, info: Conn{Identity: id, Mode: mode, Remote: r.RemoteAddr, Since: g.cfg.Now()}}
	if rc != nil {
		rc.describe(&t.info)
	}
	if err = g.handshake(ctx, t); err != nil {
		g.cfg.Logger.WarnContext(ctx, "tunnel handshake failed", "identity", identityKey(id), "err", err)
		_ = ws.Close(websocket.StatusPolicyViolation, "handshake failed")
		return
	}
	g.register(ctx, t)
	if rc != nil {
		rc.registered(ctx, id)
	}
	reason := g.serve(ctx, t)
	g.unregister(ctx, t, reason)
}

func (g *Gateway) handshake(ctx context.Context, t *tunnel) error {
	hctx, cancel := context.WithTimeout(ctx, helloTimeout)
	defer cancel()
	f, err := g.read(hctx, t)
	if err != nil {
		return err
	}
	hello := f.GetHello()
	if hello == nil {
		return errors.New("first frame must be Hello")
	}
	if hello.GetMode() != t.info.Mode {
		return fmt.Errorf("hello mode %v does not match the certificate", hello.GetMode())
	}
	chosen, err := protocol.Negotiate(hello.GetProtocolVersions(), protocol.Supported())
	if err != nil {
		return err
	}
	t.info.SessionID = newSessionID()
	t.info.Hello = hello
	return g.send(ctx, t, &agentv1.Frame{Body: &agentv1.Frame_HelloAck{HelloAck: &agentv1.HelloAck{
		ProtocolVersion:   chosen,
		SessionId:         t.info.SessionID,
		HeartbeatInterval: durationpb.New(g.cfg.Heartbeat),
		ServerTime:        timestamppb.New(g.cfg.Now()),
		SnapshotRequired:  true, // no resume until state sync (#23)
	}}})
}

// read reads one frame and checks it is well formed and from this agent.
func (g *Gateway) read(ctx context.Context, t *tunnel) (*agentv1.Frame, error) {
	typ, data, err := t.ws.Read(ctx)
	if err != nil {
		return nil, err
	}
	if typ != websocket.MessageBinary {
		return nil, fmt.Errorf("%w: text messages are not allowed", errViolation)
	}
	f := &agentv1.Frame{}
	if err = proto.Unmarshal(data, f); err != nil {
		return nil, fmt.Errorf("%w: decoding frame: %w", errViolation, err)
	}
	if err = protocol.ValidateFrame(f); err != nil {
		return nil, fmt.Errorf("%w: %w", errViolation, err)
	}
	if !sameIdentity(f.GetOrigin(), t.info.Identity) {
		return nil, fmt.Errorf("%w: frame origin %s is not the certificate's identity %s", errViolation,
			identityKey(f.GetOrigin()), identityKey(t.info.Identity))
	}
	return f, nil
}

func (g *Gateway) send(ctx context.Context, t *tunnel, f *agentv1.Frame) error {
	t.sendMu.Lock()
	defer t.sendMu.Unlock()
	t.seq++
	f.Seq = t.seq
	f.Origin = t.info.Identity
	data, err := proto.Marshal(f)
	if err != nil {
		return err
	}
	return t.ws.Write(ctx, websocket.MessageBinary, data)
}

// serve runs the read and ping loops until the tunnel ends; it returns why.
func (g *Gateway) serve(ctx context.Context, t *tunnel) string {
	errs := make(chan error, 2)
	go func() { errs <- g.pingLoop(ctx, t.ws, func() bool { return g.busy(t) }) }()
	// Reads use a context that is never cancelled: cancelling a coder/websocket
	// read tears the connection down without a close frame. Closing the
	// connection below ends the read instead, after a proper close handshake.
	readCtx := context.WithoutCancel(ctx)
	queue := make(chan *agentv1.Frame, g.cfg.FrameQueue)
	var handler sync.WaitGroup
	handler.Add(1)
	go func() { // hands frames to OnFrame in order, off the read loop
		defer handler.Done()
		for f := range queue {
			g.cfg.OnFrame(ctx, t.info, f)
		}
	}()
	go func() {
		defer close(queue)
		for {
			f, err := g.read(readCtx, t)
			if err == nil {
				t.lastRead.Store(g.cfg.Now().UnixNano())
				err = g.throttle(ctx, t, f)
			}
			if err != nil {
				errs <- err
				return
			}
			g.enqueue(ctx, t, queue, f)
		}
	}()
	var err error
	select {
	case err = <-errs:
	case <-ctx.Done():
		err = context.Cause(ctx)
	}
	t.cancel(err)
	defer handler.Wait() // OnFrame isn't called after serve returns
	status := websocket.StatusNormalClosure
	if errors.Is(err, errShutdown) {
		status = websocket.StatusGoingAway
	}
	if errors.Is(err, errReplaced) || errors.Is(err, errTakenOver) || errors.Is(err, errInvalidated) || errors.Is(err, errViolation) || errors.Is(err, errRateLimited) {
		status = websocket.StatusPolicyViolation
	}
	if errors.Is(err, errDead) {
		_ = t.ws.CloseNow() // the peer isn't answering: no close handshake to wait for
	} else {
		_ = t.ws.Close(status, closeReason(err))
	}
	return closeReason(err)
}

func closeReason(err error) string {
	if err == nil {
		return "closed"
	}
	s := err.Error()
	if len(s) > 100 { // close reasons are limited to 123 bytes
		s = s[:100]
	}
	return s
}

func (g *Gateway) pingLoop(ctx context.Context, ws frameConn, busy func() bool) error {
	tick := time.NewTicker(g.cfg.Heartbeat)
	defer tick.Stop()
	missed := 0
	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-tick.C:
		}
		pctx, cancel := context.WithTimeout(ctx, g.cfg.Heartbeat)
		err := ws.Ping(pctx)
		cancel()
		if err == nil || busy() {
			// A pong waits behind any data the agent already sent, so frames
			// still arriving (or a read loop paused by the hub's own
			// back-pressure) prove the agent is alive too.
			missed = 0
			continue
		}
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if missed++; missed >= missedPongs {
			return fmt.Errorf("%w: %d missed pongs", errDead, missed)
		}
	}
}

// busy reports whether the tunnel showed life without a pong: a frame read
// within the last heartbeat interval, or reading paused by the hub itself.
func (g *Gateway) busy(t *tunnel) bool {
	return t.paused.Load() || g.cfg.Now().Sub(time.Unix(0, t.lastRead.Load())) < g.cfg.Heartbeat
}

var (
	errViolation   = errors.New("protocol violation")
	errRateLimited = errors.New("agent exceeded its frame rate limit")
	errDead        = errors.New("dead connection")
	errReplaced    = errors.New("replaced by a newer connection from the same agent")
	errInvalidated = errors.New("agent revoked or key superseded")
)

func (g *Gateway) register(ctx context.Context, t *tunnel) {
	key := identityKey(t.info.Identity)
	g.mu.Lock()
	if g.closed { // shutdown started during the handshake
		g.mu.Unlock()
		t.cancel(errShutdown)
		return
	}
	old := g.conns[key]
	g.conns[key] = t
	g.mu.Unlock()
	if old != nil {
		old.cancel(errReplaced)
	}
	g.cfg.Events.Connected(ctx, t.info)
}

func (g *Gateway) unregister(ctx context.Context, t *tunnel, reason string) {
	key := identityKey(t.info.Identity)
	g.mu.Lock()
	current := g.conns[key] == t
	if current {
		delete(g.conns, key)
	}
	g.mu.Unlock()
	if current {
		// ctx is the tunnel's own context, already cancelled by now: give the
		// event sink a short-lived one so it can still record the disconnect.
		ectx, cancel := context.WithTimeout(context.WithoutCancel(ctx), eventTimeout)
		defer cancel()
		g.cfg.Events.Disconnected(ectx, t.info, reason)
	}
}

// eventTimeout bounds recording a disconnect (e.g. in NATS).
const eventTimeout = 5 * time.Second

// Send delivers a frame to a connected agent.
func (g *Gateway) Send(ctx context.Context, id *agentv1.Identity, f *agentv1.Frame) error {
	g.mu.Lock()
	t := g.conns[identityKey(id)]
	g.mu.Unlock()
	if t == nil {
		return ErrNotConnected
	}
	return g.send(ctx, t, f)
}

// Agents lists the tunnels this gateway holds.
func (g *Gateway) Agents() []Conn {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]Conn, 0, len(g.conns))
	for _, t := range g.conns {
		out = append(out, t.info)
	}
	return out
}

// Connected reports whether this gateway holds id's tunnel.
func (g *Gateway) Connected(id *agentv1.Identity) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.conns[identityKey(id)] != nil
}

// errShutdown closes tunnels when the hub stops; agents reconnect elsewhere.
var errShutdown = errors.New("hub shutting down")

// CloseAll refuses new tunnels, closes every open one (hub shutdown) and waits
// up to wait for them to finish closing. Agents reconnect with backoff.
func (g *Gateway) CloseAll(wait time.Duration) {
	g.mu.Lock()
	g.closed = true
	all := make([]*tunnel, 0, len(g.conns))
	for _, t := range g.conns {
		all = append(all, t)
	}
	relays := g.relayList()
	g.mu.Unlock()
	for _, t := range all {
		t.cancel(errShutdown)
	}
	for _, rt := range relays {
		rt.cancel(errShutdown)
	}
	done := make(chan struct{})
	go func() { g.active.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(wait):
	}
}

// errTakenOver closes a tunnel when the same agent connected to another replica.
var errTakenOver = errors.New("agent connected to another gateway replica")

// Evict closes this replica's tunnel for id unless it is session (the agent
// reconnected elsewhere: the newer connection wins across replicas too).
func (g *Gateway) Evict(id *agentv1.Identity, session string) {
	g.mu.Lock()
	t := g.conns[identityKey(id)]
	g.mu.Unlock()
	if t != nil && t.info.SessionID != session {
		t.cancel(errTakenOver)
	}
}

// maxPause is the longest one rate-limit pause may be; a frame needing more
// closes the tunnel (limits set far below the agent's frame sizes).
func (g *Gateway) maxPause() time.Duration { return g.cfg.Heartbeat / 2 }

// throttle charges a frame against the tunnel's rate limits and pauses the
// read loop until the tunnel is back within them. A tunnel that would need
// a longer pause than maxPause is flooding: errRateLimited.
func (g *Gateway) throttle(ctx context.Context, t *tunnel, f *agentv1.Frame) error {
	now := g.cfg.Now()
	if t.frameLimit == nil {
		t.frameLimit = newBucket(g.cfg.FrameRate, g.cfg.FrameBurst, now)
		t.byteLimit = newBucket(g.cfg.ByteRate, g.cfg.ByteBurst, now)
	}
	pause := max(t.frameLimit.wait(1, now), t.byteLimit.wait(float64(proto.Size(f)), now))
	if pause <= 0 {
		return nil
	}
	if pause > g.maxPause() {
		return errRateLimited
	}
	timer := time.NewTimer(pause)
	defer timer.Stop()
	t.paused.Store(true)
	defer t.paused.Store(false)
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// enqueue hands a frame to the tunnel's handler. Snapshot chunks wait for
// room (back-pressure: TCP slows the agent; losing a chunk would waste the
// snapshot); the tunnel counts as alive meanwhile (see pingLoop). Other
// frames are dropped at once when the queue is full (state recovers through
// the heartbeat hash check).
func (g *Gateway) enqueue(ctx context.Context, t *tunnel, queue chan<- *agentv1.Frame, f *agentv1.Frame) {
	select {
	case queue <- f:
		return
	default:
	}
	if f.GetSnapshot() != nil {
		t.paused.Store(true)
		defer t.paused.Store(false)
		select {
		case queue <- f:
			return
		case <-ctx.Done():
		}
	}
	g.dropped.Add(1)
	g.cfg.Logger.DebugContext(ctx, "frame queue full; dropping frame", "agent", identityKey(t.info.Identity))
}

// DroppedFrames counts frames dropped because a tunnel's queue was full.
func (g *Gateway) DroppedFrames() uint64 { return g.dropped.Load() }

// Connections returns how many tunnels this replica holds.
func (g *Gateway) Connections() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.conns)
}

// Run re-validates open tunnels on the configured interval until ctx ends.
func (g *Gateway) Run(ctx context.Context) error {
	tick := time.NewTicker(g.cfg.Revalidate)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
			g.Revalidate(ctx)
		}
	}
}

// Revalidate closes tunnels whose agent was revoked or whose key was
// superseded since they connected.
func (g *Gateway) Revalidate(ctx context.Context) {
	g.mu.Lock()
	all := make([]*tunnel, 0, len(g.conns))
	for _, t := range g.conns {
		all = append(all, t)
	}
	g.mu.Unlock()
	for _, t := range all {
		current, revoked, err := g.cfg.Directory.CurrentKey(ctx, t.info.Identity)
		switch {
		case errors.Is(err, ErrUnknownAgent) || (err == nil && (revoked || current != t.keyFP)):
			g.cfg.Logger.InfoContext(ctx, "closing tunnel", "identity", identityKey(t.info.Identity), "reason", errInvalidated)
			t.cancel(errInvalidated)
		case err != nil:
			g.cfg.Logger.WarnContext(ctx, "could not re-validate tunnel; keeping it", "identity", identityKey(t.info.Identity), "err", err)
		}
	}
	g.revalidateRelays(ctx)
}

func newSessionID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // crypto/rand never fails on supported platforms
	return hex.EncodeToString(b)
}

// LogEvents logs tunnel events (single-replica labs without NATS).
type LogEvents struct{ Logger *slog.Logger }

// Connected implements Events.
func (l LogEvents) Connected(ctx context.Context, c Conn) {
	l.Logger.InfoContext(ctx, "agent connected", "identity", identityKey(c.Identity), "session", c.SessionID, "remote", c.Remote,
		"agent_version", c.Hello.GetAgentVersion())
}

// Disconnected implements Events.
func (l LogEvents) Disconnected(ctx context.Context, c Conn, reason string) {
	l.Logger.InfoContext(ctx, "agent disconnected", "identity", identityKey(c.Identity), "session", c.SessionID, "reason", reason,
		"connected_for", time.Since(c.Since).Round(time.Second))
}
