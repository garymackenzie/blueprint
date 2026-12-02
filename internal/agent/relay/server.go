// Package relay is the agent's site relay (ADR-0019): it keeps one relay
// tunnel to the hub and carries the site's node agents over it as streams.
// In blind mode the relay only forwards bytes: each node agent runs its own
// mutual-TLS tunnel to the hub inside its stream, so the relay can't read,
// change or forge it.
//
// It must not import hub code (CLAUDE.md invariant 6).
package relay

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	relayv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/relay/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/tunnel"
	"github.com/garymackenzie/blueprint/internal/protocol"
	"github.com/garymackenzie/blueprint/internal/protocol/relaymux"
)

// DefaultPort is the relay's LAN port.
const DefaultPort = 8444

// Errors.
var (
	// ErrNoUpstream means the relay has no tunnel to the hub right now.
	ErrNoUpstream = errors.New("relay has no tunnel to the hub")
	errRenewed    = errors.New("certificate renewed: reconnecting")
	errHubSilent  = errors.New("nothing heard from the hub: relay tunnel presumed dead")
)

const (
	preambleTimeout = 5 * time.Second
	silentAfter     = 3 // heartbeat intervals without hearing from the hub
)

// Server is a site relay.
type Server struct {
	// URL is the gateway's relay endpoint, e.g. wss://hub:8443/v1/relay.
	URL string
	// RootCAs trusted for the hub's certificate; nil means Credentials' HubRoots.
	RootCAs *x509.CertPool
	// Listen is the LAN address node agents connect to (default ":8444").
	// Empty with ListenOff set means in-process streams only.
	Listen    string
	ListenOff bool
	// MaxStreams bounds the node agents carried at once (default 64).
	MaxStreams int
	// MaxRegistration bounds the registrations carried at once (default
	// DefaultMaxRegistration); each LAN address is also rate limited.
	MaxRegistration int
	Version         string
	Log             *slog.Logger
	// MinBackoff and MaxBackoff bound reconnect delays (default 1s and 5m).
	MinBackoff, MaxBackoff time.Duration

	mu      sync.Mutex
	creds   *tunnel.Credentials
	have    chan struct{}
	renewed chan struct{}
	up      *upstream // the current relay tunnel, nil while down
	addr    net.Addr  // where the LAN listener listens, once it does
	once    sync.Once
	trust   trustState // trusted mode: serving certificate, refusals
	regs    regLimits  // registration streams (ADR-0022)
}

type upstream struct {
	ws       *websocket.Conn
	mux      *relaymux.Mux
	sendMu   sync.Mutex
	trust    atomic.Int32 // agentv1.RelayTrust granted by the hub
	interval time.Duration
	// registration: the hub accepts registration streams (ADR-0022).
	registration bool
}

// heartbeat is the hub's heartbeat interval (default 30s).
func (u *upstream) heartbeat() time.Duration {
	if u.interval <= 0 {
		return 30 * time.Second
	}
	return u.interval
}

// trusted reports whether the hub lets this relay vouch now.
func (u *upstream) trusted() bool {
	return agentv1.RelayTrust(u.trust.Load()) == agentv1.RelayTrust_RELAY_TRUST_TRUSTED
}

func (u *upstream) send(ctx context.Context, f *relayv1.RelayFrame) error {
	data, err := proto.Marshal(f)
	if err != nil {
		return err
	}
	u.sendMu.Lock()
	defer u.sendMu.Unlock()
	return u.ws.Write(ctx, websocket.MessageBinary, data)
}

func (s *Server) init() {
	s.once.Do(func() {
		s.have = make(chan struct{})
		s.renewed = make(chan struct{}, 1)
		if s.Listen == "" && !s.ListenOff {
			s.Listen = fmt.Sprintf(":%d", DefaultPort)
		}
		if s.MaxStreams <= 0 {
			s.MaxStreams = 64
		}
		if s.MaxRegistration <= 0 {
			s.MaxRegistration = DefaultMaxRegistration
		}
		if s.MinBackoff <= 0 {
			s.MinBackoff = time.Second
		}
		if s.MaxBackoff <= 0 {
			s.MaxBackoff = 5 * time.Minute
		}
		if s.Log == nil {
			s.Log = slog.New(slog.DiscardHandler)
		}
	})
}

// SetCredentials installs the relay agent's current certificate; a later
// call (a renewal) reconnects the relay tunnel with the new one.
func (s *Server) SetCredentials(cr tunnel.Credentials) {
	s.init()
	s.mu.Lock()
	first := s.creds == nil
	s.creds = &cr
	s.mu.Unlock()
	if first {
		close(s.have)
		return
	}
	select {
	case s.renewed <- struct{}{}:
	default:
	}
}

func (s *Server) credentials() *tunnel.Credentials {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.creds
}

// Ready reports whether the relay tunnel is up.
func (s *Server) Ready() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.up != nil
}

// Streams returns how many node agents the relay carries now.
func (s *Server) Streams() int {
	s.mu.Lock()
	up := s.up
	s.mu.Unlock()
	if up == nil {
		return 0
	}
	return up.mux.Streams()
}

// Addr is the LAN listener's address, or nil before it listens.
func (s *Server) Addr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addr
}

// DialLocal opens a stream for an agent in this process (the relay's own
// agent): the tunnel's connection, without the LAN hop. It has the
// tunnel.Client DialContext signature.
func (s *Server) DialLocal(ctx context.Context, _, _ string) (net.Conn, error) {
	s.mu.Lock()
	up := s.up
	s.mu.Unlock()
	if up == nil {
		return nil, ErrNoUpstream
	}
	return up.mux.Open(ctx, &relayv1.Open{LanRemote: "local"})
}

// Run serves the LAN listener and keeps the relay tunnel open until ctx
// ends.
func (s *Server) Run(ctx context.Context) error {
	s.init()
	var ln net.Listener
	if !s.ListenOff {
		lc := net.ListenConfig{KeepAliveConfig: keepAlive}
		var err error
		if ln, err = lc.Listen(ctx, "tcp", s.Listen); err != nil {
			return fmt.Errorf("relay listening on %s: %w", s.Listen, err)
		}
		s.mu.Lock()
		s.addr = ln.Addr()
		s.mu.Unlock()
		s.Log.InfoContext(ctx, "relay listening", "addr", ln.Addr().String())
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if ln != nil {
		wg.Add(2)
		go func() { defer wg.Done(); s.acceptLAN(ctx, ln) }()
		go func() { defer wg.Done(); <-ctx.Done(); _ = ln.Close() }()
	}
	select {
	case <-ctx.Done():
		return nil
	case <-s.have:
	}
	attempt := 0
	for {
		began := time.Now()
		err := s.session(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if time.Since(began) > s.MaxBackoff {
			attempt = 0
		}
		delay := time.Duration(0)
		if !errors.Is(err, errRenewed) {
			delay = backoff(s.MinBackoff, s.MaxBackoff, attempt)
			attempt++
			s.Log.WarnContext(ctx, "relay tunnel down; reconnecting", "err", err, "in", delay.Round(time.Millisecond))
		}
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil
		case <-s.renewed:
			t.Stop()
		case <-t.C:
		}
	}
}

// keepAlive notices a node or relay host that vanished without a reset
// (ADR-0019 §6): about 25 seconds.
var keepAlive = net.KeepAliveConfig{Enable: true, Idle: 10 * time.Second, Interval: 5 * time.Second, Count: 3}

// backoff is "full jitter": a random delay up to min(maxB, minB·2^attempt).
func backoff(minB, maxB time.Duration, attempt int) time.Duration {
	ceiling := minB
	for i := 0; i < attempt && ceiling < maxB; i++ {
		ceiling *= 2
	}
	ceiling = min(ceiling, maxB)
	return time.Duration(rand.Int64N(int64(ceiling) + 1)) //nolint:gosec // jitter, not security
}

// session runs one relay tunnel: dial, handshake, then frames until it ends.
func (s *Server) session(ctx context.Context) error {
	select { // a renewal signalled before this dial is covered by it
	case <-s.renewed:
	default:
	}
	cr := s.credentials()
	roots := s.RootCAs
	if roots == nil {
		roots = cr.HubRoots
	}
	var heard atomic.Int64
	ws, err := tunnel.DialHub(ctx, tunnel.DialConfig{
		URL: s.URL, Subprotocol: protocol.RelayID, RootCAs: roots, Compression: websocket.CompressionDisabled,
		Certificate: func() *tls.Certificate { return &s.credentials().Certificate },
		OnPing:      func() { heard.Store(time.Now().UnixNano()) },
	})
	if err != nil {
		return err
	}
	defer func() { _ = ws.CloseNow() }()
	ws.SetReadLimit(relaymux.MaxData + 4<<10)
	up := &upstream{ws: ws}
	if err = up.send(ctx, &relayv1.RelayFrame{Body: &relayv1.RelayFrame_Hello{Hello: &relayv1.RelayHello{
		ProtocolVersions: protocol.RelaySupported(), AgentVersion: s.Version, MaxStreams: uint32(s.MaxStreams), //nolint:gosec // small configured limit
	}}}); err != nil {
		return err
	}
	hctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	f, err := readFrame(hctx, ws)
	cancel()
	if err != nil {
		return fmt.Errorf("waiting for RelayHelloAck: %w", err)
	}
	ack := f.GetHelloAck()
	if ack == nil {
		return errors.New("hub's first relay frame was not RelayHelloAck")
	}
	up.trust.Store(int32(ack.GetTrust()))
	up.registration = ack.GetRegistration()
	interval := ack.GetHeartbeatInterval().AsDuration()
	if interval <= 0 {
		interval = 30 * time.Second
	}
	up.interval = interval
	sctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	up.mux = relaymux.New(sctx, relaymux.Config{
		Send: up.send, Window: ack.GetInitialWindow(), Opener: true,
		MaxStreams: min(s.MaxStreams, int(max(ack.GetMaxStreams(), 1))),
	})
	defer up.mux.Close(errors.New("relay tunnel closed"))
	s.mu.Lock()
	s.up = up
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.up == up {
			s.up = nil
		}
		s.mu.Unlock()
	}()
	s.Log.InfoContext(ctx, "relay tunnel connected", "session", ack.GetSessionId(), "trust", ack.GetTrust().String())
	heard.Store(time.Now().UnixNano())
	readDone := make(chan struct{})
	defer func() { _ = ws.CloseNow(); <-readDone }()
	go func() { defer close(readDone); s.readLoop(sctx, stop, up, &heard) }()
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-sctx.Done():
			if ctx.Err() != nil {
				_ = ws.Close(websocket.StatusGoingAway, "relay stopping")
			}
			return context.Cause(sctx)
		case <-s.renewed:
			_ = ws.Close(websocket.StatusNormalClosure, "certificate renewed")
			return errRenewed
		case <-tick.C:
			if time.Since(time.Unix(0, heard.Load())) > silentAfter*interval {
				return errHubSilent
			}
		}
	}
}

// readLoop hands the hub's frames to the multiplexer until the tunnel ends.
func (s *Server) readLoop(ctx context.Context, stop context.CancelCauseFunc, up *upstream, heard *atomic.Int64) {
	for {
		f, err := readFrame(context.WithoutCancel(ctx), up.ws)
		if err != nil {
			stop(err)
			return
		}
		heard.Store(time.Now().UnixNano())
		switch b := f.GetBody().(type) {
		case *relayv1.RelayFrame_Authenticated:
			s.Log.DebugContext(ctx, "relayed agent authenticated", "stream", b.Authenticated.GetStreamId(), "agent", b.Authenticated.GetIdentity().String())
		case *relayv1.RelayFrame_Trust:
			up.trust.Store(int32(b.Trust.GetTrust()))
		default:
			if err = up.mux.Deliver(f); err != nil { //nolint:contextcheck // the mux uses the tunnel's context
				stop(err)
				return
			}
		}
	}
}

func readFrame(ctx context.Context, ws *websocket.Conn) (*relayv1.RelayFrame, error) {
	typ, data, err := ws.Read(ctx)
	if err != nil {
		return nil, err
	}
	if typ != websocket.MessageBinary {
		return nil, errors.New("hub sent a text message")
	}
	f := &relayv1.RelayFrame{}
	if err = proto.Unmarshal(data, f); err != nil {
		return nil, fmt.Errorf("decoding relay frame: %w", err)
	}
	return f, nil
}

func (s *Server) acceptLAN(ctx context.Context, ln net.Listener) {
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() == nil {
				s.Log.WarnContext(ctx, "relay listener stopped", "err", err)
			}
			return
		}
		wg.Add(1)
		go func() { defer wg.Done(); s.serveLAN(ctx, c) }()
	}
}

// serveLAN handles one node agent's connection: the preamble, then (blind
// mode) its bytes both ways over a stream until either side ends.
func (s *Server) serveLAN(ctx context.Context, c net.Conn) {
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(preambleTimeout))
	br := bufio.NewReaderSize(c, 4<<10)
	open, err := ReadOpen(br)
	if err != nil {
		s.Log.DebugContext(ctx, "relay connection without a preamble", "remote", c.RemoteAddr().String(), "err", err)
		return
	}
	s.mu.Lock()
	up := s.up
	s.mu.Unlock()
	if open.GetPurpose() != relayv1.StreamPurpose_STREAM_PURPOSE_TUNNEL_UNSPECIFIED {
		s.serveRegistration(ctx, c, br, open, up) // always blind
		return
	}
	// Trusted when the hub trusts this relay, unless the node refuses to
	// be vouched for (BP_RELAY_TRUST=never): it is then carried blind.
	trust := agentv1.RelayTrust_RELAY_TRUST_BLIND
	if up != nil && up.trusted() && !open.GetBlindOnly() {
		trust = agentv1.RelayTrust_RELAY_TRUST_TRUSTED
	}
	reply := func(st relayv1.LanReply_Status, msg string) bool {
		return WriteReply(c, &relayv1.LanReply{Status: st, Trust: trust, Message: msg}) == nil
	}
	switch {
	case up == nil:
		reply(relayv1.LanReply_STATUS_NO_UPSTREAM, "no tunnel to the hub")
		return
	case open.GetProbe():
		reply(relayv1.LanReply_STATUS_READY, "")
		return
	case trust == agentv1.RelayTrust_RELAY_TRUST_TRUSTED:
		if up.mux.Streams() >= s.MaxStreams {
			reply(relayv1.LanReply_STATUS_BUSY, "stream limit reached")
			return
		}
		if reply(relayv1.LanReply_STATUS_READY, "") {
			_ = c.SetDeadline(time.Time{})
			s.serveTrusted(ctx, c, br, up)
		}
		return
	}
	st, err := up.mux.Open(ctx, &relayv1.Open{LanRemote: c.RemoteAddr().String()})
	if err != nil {
		reply(relayv1.LanReply_STATUS_BUSY, err.Error())
		return
	}
	defer func() { _ = st.Close() }()
	if !reply(relayv1.LanReply_STATUS_READY, "") {
		return
	}
	_ = c.SetDeadline(time.Time{})
	s.Log.DebugContext(ctx, "relaying node agent", "remote", c.RemoteAddr().String(), "claims", open.GetClaimed().String(), "stream", st.ID())
	pipe(c, br, st)
}

// pipe copies both ways until either direction ends, then closes both.
func pipe(c net.Conn, r io.Reader, st *relaymux.Stream) {
	done := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(st, r); done <- struct{}{} }()
	go func() { _, _ = io.Copy(c, st); done <- struct{}{} }()
	<-done
	_ = c.Close()
	_ = st.Close()
	<-done
}
