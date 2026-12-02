// Package tunnel is the agent's side of the hub tunnel (ADR-0009): one
// long-lived WebSocket over mutual TLS that the agent opens and keeps open.
// It reconnects with exponential backoff and full jitter (so a fleet doesn't
// reconnect in lockstep after a hub restart), works through HTTPS proxies,
// presents the agent's current certificate, and reconnects after renewal.
//
// It must not import hub code (CLAUDE.md invariant 6).
package tunnel

import (
	"context"
	cryptorand "crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/protocol"
)

// Credentials are the agent's current certificate and identity.
type Credentials struct {
	Certificate tls.Certificate
	Identity    *agentv1.Identity
	Mode        agentv1.AgentMode
	// HubRoots, if set and Client.RootCAs is nil, are trusted for the
	// gateway's certificate (see the agent app: system roots plus the
	// Blueprint root from the agent's own chain).
	HubRoots *x509.CertPool
}

// ErrNotConnected is returned by Send while there is no tunnel.
var ErrNotConnected = errors.New("tunnel not connected")

// errRenewed ends a connection so the agent reconnects with its new certificate.
var (
	errRenewed = errors.New("certificate renewed: reconnecting")
	// errReconnect ends a connection because Reconnect asked for a new one.
	errReconnect = errors.New("reconnecting on request")
	// errHubSilent: nothing (frame or ping) heard from the hub for
	// silentAfter heartbeat intervals, so the connection is presumed dead.
	errHubSilent = errors.New("nothing heard from the hub: connection presumed dead")
	// ErrHTTPSProxy is returned for an https:// proxy, which isn't supported
	// (the hub's TLS settings would wrongly apply to the proxy hop).
	ErrHTTPSProxy = errors.New("https:// proxies are not supported: use an http:// proxy URL (the hub connection inside it is still TLS)")
)

// StateSource is the agent's observed state as the tunnel needs it
// (ADR-0010): the generation and hash for every heartbeat, and the full
// state when the hub asks for a snapshot.
type StateSource interface {
	// Version returns the current generation and protocol.StateHash bytes.
	Version() (generation uint64, hash []byte)
	// Snapshot returns the full state at one generation, split into chunks
	// (each well under 1 MiB encoded, ADR-0007), and its hash.
	Snapshot() (generation uint64, hash []byte, chunks [][]*agentv1.Resource)
}

// EmptyState is a StateSource with nothing observed yet (generation 0).
type EmptyState struct{}

// Version implements StateSource.
func (EmptyState) Version() (uint64, []byte) { var h protocol.StateHash; return 0, h.Bytes() }

// Snapshot implements StateSource.
func (EmptyState) Snapshot() (uint64, []byte, [][]*agentv1.Resource) {
	var h protocol.StateHash
	return 0, h.Bytes(), nil
}

// silentAfter is how many heartbeat intervals without hearing from the hub
// end a session. The gateway pings once per interval.
const silentAfter = 3

// Client keeps the agent's tunnel open.
type Client struct {
	// URL is the gateway address, e.g. wss://hub.example.com:8443/v1/tunnel.
	URL string
	// RootCAs trusted for the hub's certificate; nil means the system roots.
	RootCAs *x509.CertPool
	// Version is the agent build version sent in Hello.
	Version string
	// OnFrame receives frames from the hub other than HelloAck. It runs on
	// the read loop: it must not block for long.
	OnFrame func(ctx context.Context, f *agentv1.Frame)
	// OnSessionEnd, if set, runs after each tunnel session ends (MCP
	// sessions don't survive a reconnect).
	OnSessionEnd func()
	// Capabilities are reported in Hello, e.g. "mcp".
	Capabilities []string
	// RelayAddresses, if set, is reported in Hello: where node agents can
	// reach this agent's relay (ADR-0019).
	RelayAddresses func() []string
	// OnCredentials, if set, also receives every certificate given to
	// SetCredentials (e.g. for the site relay, which uses the same one).
	OnCredentials func(Credentials)
	// OnSessionResult, if set, is told how each connection attempt ended
	// (the site relay's path choice uses it).
	OnSessionResult func(SessionResult)
	// State is reported in heartbeats and sent as a snapshot whenever the
	// hub asks (HelloAck.snapshot_required, ResyncRequest). Default
	// EmptyState.
	State StateSource
	Log   *slog.Logger
	// MinBackoff and MaxBackoff bound reconnect delays (default 1s and 5m).
	MinBackoff, MaxBackoff time.Duration
	// DialContext, if set, opens the connection the tunnel runs over (TLS to
	// the hub still happens inside it), e.g. a stream through the site relay
	// (ADR-0019). HTTPS_PROXY is not used then. Default: a TCP connection.
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)
	// DialTLS, if set, opens the connection and its TLS itself (taking
	// precedence over DialContext): given the hub's TLS configuration, it
	// may instead complete TLS with a trusted site relay (ADR-0019 §3).
	DialTLS func(ctx context.Context, network, addr string, hub *tls.Config) (net.Conn, error)
	// Sleep and Jitter are replaceable in tests.
	Sleep  func(ctx context.Context, d time.Duration) error
	Jitter func(max time.Duration) time.Duration

	mu        sync.Mutex
	creds     *Credentials
	have      chan struct{} // closed once credentials exist
	renewed   chan struct{}
	reconnect chan struct{}
	conn      *conn
	start     time.Time
}

type conn struct {
	ws      *websocket.Conn
	mu      sync.Mutex
	seq     uint64
	id      *agentv1.Identity
	session string
	// stream is held from taking a snapshot until its last chunk is sent, and
	// by Send: a delta taken after a snapshot can't reach the hub before it
	// (the hub would drop it as already covered, ADR-0010).
	stream sync.Mutex
}

func (c *Client) init() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.have == nil {
		c.have = make(chan struct{})
		c.renewed = make(chan struct{}, 1)
		c.reconnect = make(chan struct{}, 1)
		c.start = time.Now()
	}
	if c.MinBackoff <= 0 {
		c.MinBackoff = time.Second
	}
	if c.MaxBackoff <= 0 {
		c.MaxBackoff = 5 * time.Minute
	}
	if c.Log == nil {
		c.Log = slog.New(slog.DiscardHandler)
	}
	if c.OnFrame == nil {
		c.OnFrame = func(context.Context, *agentv1.Frame) {}
	}
	if c.Sleep == nil {
		c.Sleep = func(ctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				return nil
			}
		}
	}
	if c.Jitter == nil {
		c.Jitter = func(max time.Duration) time.Duration { return time.Duration(rand.Int64N(int64(max) + 1)) } //nolint:gosec // jitter, not security
	}
}

// SetCredentials installs the agent's current certificate. After the first
// call the tunnel connects; later calls (renewals) make it reconnect so the
// hub sees the new certificate.
func (c *Client) SetCredentials(cr Credentials) {
	c.init()
	c.mu.Lock()
	first := c.creds == nil
	c.creds = &cr
	c.mu.Unlock()
	if c.OnCredentials != nil {
		c.OnCredentials(cr)
	}
	if first {
		close(c.have)
		return
	}
	select {
	case c.renewed <- struct{}{}:
	default:
	}
}

func (c *Client) credentials() *Credentials {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.creds
}

// SessionResult is how one connection attempt ended.
type SessionResult struct {
	// Established is true once the hub answered Hello.
	Established bool
	// HubClosed is true when the hub ended the session with a close frame
	// (shutdown, replacement), as opposed to the connection failing.
	HubClosed bool
	Err       error
}

// Reconnect ends the current connection, if any, and connects again at
// once (e.g. to move back to the site relay).
func (c *Client) Reconnect() {
	c.init()
	select {
	case c.reconnect <- struct{}{}:
	default:
	}
}

// Connected reports whether the tunnel is up.
func (c *Client) Connected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn != nil
}

// Run keeps the tunnel open until ctx ends.
func (c *Client) Run(ctx context.Context) error {
	c.init()
	select {
	case <-ctx.Done():
		return nil
	case <-c.have:
	}
	attempt := 0
	for {
		began := time.Now()
		established, err := c.session(ctx)
		if ctx.Err() != nil {
			return nil //nolint:nilerr // stopping: the session ended because ctx was cancelled
		}
		if c.OnSessionResult != nil {
			c.OnSessionResult(SessionResult{Established: established, HubClosed: websocket.CloseStatus(err) != -1, Err: err})
		}
		if time.Since(began) > c.MaxBackoff { // a long, healthy session resets the backoff
			attempt = 0
		}
		delay := c.backoff(attempt)
		if errors.Is(err, errRenewed) || errors.Is(err, errReconnect) {
			delay = 0
		} else {
			attempt++
			c.Log.WarnContext(ctx, "tunnel down; reconnecting", "err", err, "in", delay.Round(time.Millisecond))
		}
		if c.wait(ctx, delay) != nil {
			return nil //nolint:nilerr // stopping during the backoff wait (ctx cancelled)
		}
	}
}

// wait sleeps for the backoff, ending early if the certificate is renewed
// (the gateway refuses the superseded key, so waiting longer is pointless)
// or a reconnect is asked for (e.g. the site relay is back, and the backoff
// grew while the hub was unreachable directly). It returns an error only
// when ctx ends.
func (c *Client) wait(ctx context.Context, d time.Duration) error {
	wctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	defer func() { cancel(); <-done }()
	go func() { // owned by wait: ends when wctx is cancelled
		defer close(done)
		select {
		case <-c.renewed:
			cancel()
		case <-c.reconnect:
			cancel()
		case <-wctx.Done():
		}
	}()
	_ = c.Sleep(wctx, d)
	return ctx.Err()
}

// backoff is "full jitter": a random delay up to min(Max, Min·2^attempt).
func (c *Client) backoff(attempt int) time.Duration {
	ceiling := c.MinBackoff
	for i := 0; i < attempt && ceiling < c.MaxBackoff; i++ {
		ceiling *= 2
	}
	ceiling = min(ceiling, c.MaxBackoff)
	return c.Jitter(ceiling)
}

// refuseHTTPS wraps a proxy chooser (http.ProxyFromEnvironment) so an
// https:// proxy fails with ErrHTTPSProxy.
func refuseHTTPS(next func(*http.Request) (*url.URL, error)) func(*http.Request) (*url.URL, error) {
	return func(r *http.Request) (*url.URL, error) {
		u, err := next(r)
		if err == nil && u != nil && u.Scheme == "https" {
			return nil, ErrHTTPSProxy
		}
		return u, err
	}
}

func (c *Client) dial(ctx context.Context, heard *atomic.Int64) (*websocket.Conn, error) {
	roots := c.RootCAs
	if roots == nil {
		roots = c.credentials().HubRoots
	}
	return DialHub(ctx, DialConfig{
		URL: c.URL, Subprotocol: protocol.ID, RootCAs: roots, Compression: websocket.CompressionNoContextTakeover,
		Certificate: func() *tls.Certificate { cr := c.credentials(); return &cr.Certificate },
		DialContext: c.DialContext, DialTLS: c.DialTLS,
		OnPing: func() { heard.Store(time.Now().UnixNano()) },
	})
}

// DialConfig configures DialHub.
type DialConfig struct {
	// URL is the gateway endpoint, e.g. wss://hub:8443/v1/tunnel.
	URL string
	// Subprotocol is the WebSocket subprotocol the hub must accept.
	Subprotocol string
	// RootCAs are trusted for the hub's certificate; nil means the system roots.
	RootCAs *x509.CertPool
	// Certificate returns the agent's current client certificate.
	Certificate func() *tls.Certificate
	Compression websocket.CompressionMode
	// DialContext, if set, opens the underlying connection (no proxy then).
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)
	// DialTLS, if set, opens the connection with its TLS, given the hub's
	// TLS configuration (its ServerName set from the address).
	DialTLS func(ctx context.Context, network, addr string, hub *tls.Config) (net.Conn, error)
	// OnPing runs when the hub pings.
	OnPing func()
}

// DialHub opens a WebSocket to the hub over mutual TLS with the agent's
// certificate, honouring HTTPS_PROXY (http:// proxies only) unless
// DialContext is set. Used by the tunnel and by the site relay.
func DialHub(ctx context.Context, cfg DialConfig) (*websocket.Conn, error) {
	tlsCfg := &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    cfg.RootCAs,
		NextProtos: []string{"http/1.1"},
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
			return cfg.Certificate(), nil
		},
	}
	tr := &http.Transport{Proxy: refuseHTTPS(http.ProxyFromEnvironment), TLSClientConfig: tlsCfg, ForceAttemptHTTP2: false}
	if cfg.DialContext != nil {
		tr.Proxy, tr.DialContext = nil, cfg.DialContext
	}
	if cfg.DialTLS != nil {
		tr.Proxy = nil
		tr.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			hub := tlsCfg.Clone()
			hub.ServerName, _, _ = net.SplitHostPort(addr)
			return cfg.DialTLS(ctx, network, addr, hub)
		}
	}
	defer tr.CloseIdleConnections()
	dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ws, resp, err := websocket.Dial(dctx, cfg.URL, &websocket.DialOptions{
		HTTPClient:      &http.Client{Transport: tr},
		Subprotocols:    []string{cfg.Subprotocol},
		CompressionMode: cfg.Compression,
		OnPingReceived: func(context.Context, []byte) bool {
			if cfg.OnPing != nil {
				cfg.OnPing()
			}
			return true // reply with a pong
		},
	})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		if resp != nil {
			return nil, fmt.Errorf("dialling hub (HTTP %d): %w", resp.StatusCode, err)
		}
		return nil, fmt.Errorf("dialling hub: %w", err)
	}
	if ws.Subprotocol() != cfg.Subprotocol {
		_ = ws.Close(websocket.StatusPolicyViolation, "subprotocol")
		return nil, fmt.Errorf("hub did not accept subprotocol %s", cfg.Subprotocol)
	}
	return ws, nil
}

// session runs one connection: dial, handshake, heartbeats and reads. It
// reports whether the hub answered Hello.
func (c *Client) session(ctx context.Context) (bool, error) {
	select { // a renewal or reconnect signalled before this dial is covered by it
	case <-c.renewed:
	default:
	}
	select {
	case <-c.reconnect:
	default:
	}
	cr := c.credentials()
	var heard atomic.Int64
	ws, err := c.dial(ctx, &heard)
	if err != nil {
		return false, err
	}
	defer func() { _ = ws.CloseNow() }()
	ws.SetReadLimit(4 << 20)
	cn := &conn{ws: ws, id: cr.Identity}
	if err = cn.send(ctx, &agentv1.Frame{Body: &agentv1.Frame_Hello{Hello: &agentv1.Hello{
		Mode: cr.Mode, AgentVersion: c.Version, ProtocolVersions: protocol.Supported(), Capabilities: c.Capabilities,
		RelayAddresses: c.relayAddresses(),
	}}}); err != nil {
		return false, err
	}
	hctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	ack, err := read(hctx, ws)
	cancel()
	if err != nil {
		return false, fmt.Errorf("waiting for HelloAck: %w", err)
	}
	ha := ack.GetHelloAck()
	if ha == nil {
		return false, errors.New("hub's first frame was not HelloAck")
	}
	cn.session = ha.GetSessionId()
	interval := ha.GetHeartbeatInterval().AsDuration()
	if interval <= 0 {
		interval = 30 * time.Second
	}
	c.mu.Lock()
	c.conn = cn
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		if c.conn == cn {
			c.conn = nil
		}
		c.mu.Unlock()
		if c.OnSessionEnd != nil {
			c.OnSessionEnd()
		}
	}()
	c.Log.InfoContext(ctx, "tunnel connected", "session", cn.session, "heartbeat", interval)
	heard.Store(time.Now().UnixNano())
	resync := make(chan struct{}, 1) // the hub asked for a snapshot
	if ha.GetSnapshotRequired() {
		resync <- struct{}{}
	}

	sctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	go c.readLoop(sctx, stop, ws, &heard, resync)
	return true, c.heartbeatLoop(ctx, sctx, ws, cn, interval, &heard, resync)
}

// readLoop hands the hub's frames to OnFrame and notes snapshot requests
// (served by the heartbeat loop, so reads keep flowing). The read context is
// never cancelled (see the gateway): closing the connection ends it.
func (c *Client) readLoop(ctx context.Context, stop context.CancelCauseFunc, ws *websocket.Conn, heard *atomic.Int64, resync chan<- struct{}) {
	for {
		f, err := read(context.WithoutCancel(ctx), ws)
		if err != nil {
			stop(err)
			return
		}
		heard.Store(time.Now().UnixNano())
		if f.GetResync() != nil {
			select {
			case resync <- struct{}{}:
			default: // one is already due
			}
		}
		c.OnFrame(ctx, f)
	}
}

// heartbeatLoop sends heartbeats (with the state's generation and hash) and
// snapshots when asked, until the session ends.
func (c *Client) heartbeatLoop(ctx, sctx context.Context, ws *websocket.Conn, cn *conn, interval time.Duration, heard *atomic.Int64, resync <-chan struct{}) error {
	for {
		// Heartbeats at the hub's interval, ±10% jitter so a fleet spreads out.
		t := time.NewTimer(interval - interval/10 + c.Jitter(interval/5))
		select {
		case <-sctx.Done():
			t.Stop()
			if ctx.Err() != nil {
				_ = ws.Close(websocket.StatusGoingAway, "agent stopping")
			}
			return context.Cause(sctx)
		case <-c.renewed:
			t.Stop()
			_ = ws.Close(websocket.StatusNormalClosure, "certificate renewed")
			return errRenewed
		case <-c.reconnect:
			t.Stop()
			_ = ws.Close(websocket.StatusNormalClosure, "reconnecting")
			return errReconnect
		case <-resync:
			t.Stop()
			if err := c.sendSnapshot(sctx, cn); err != nil {
				return err
			}
			continue
		case <-t.C:
		}
		// The agent checks liveness itself: a hub that vanished without a FIN
		// would otherwise go unnoticed until TCP gives up (~15 minutes).
		if time.Since(time.Unix(0, heard.Load())) > silentAfter*interval {
			return errHubSilent
		}
		gen, hash := c.state().Version()
		if err := cn.send(sctx, &agentv1.Frame{Body: &agentv1.Frame_Heartbeat{Heartbeat: &agentv1.Heartbeat{
			Generation: gen, StateHash: hash, Uptime: durationpb.New(time.Since(c.start)),
		}}}); err != nil {
			return err
		}
	}
}

func (c *Client) relayAddresses() []string {
	if c.RelayAddresses == nil {
		return nil
	}
	return c.RelayAddresses()
}

func (c *Client) state() StateSource {
	if c.State == nil {
		return EmptyState{}
	}
	return c.State
}

// sendSnapshot sends the full state under a new snapshot ID (unique per
// attempt, ADR-0007). TCP back-pressure from the gateway paces it.
func (c *Client) sendSnapshot(ctx context.Context, cn *conn) error {
	cn.stream.Lock()
	defer cn.stream.Unlock()
	gen, hash, chunks := c.state().Snapshot()
	if len(chunks) == 0 {
		chunks = [][]*agentv1.Resource{nil} // an empty state is one empty chunk
	}
	raw := make([]byte, 8)
	if _, err := cryptorand.Read(raw); err != nil {
		return fmt.Errorf("snapshot ID: %w", err)
	}
	id := hex.EncodeToString(raw)
	for i, rs := range chunks {
		s := &agentv1.StateSnapshot{
			SnapshotId: id, Generation: gen, ChunkIndex: uint32(i), ChunkCount: uint32(len(chunks)), Resources: rs, //nolint:gosec // chunk counts are small
		}
		if i == len(chunks)-1 {
			s.StateHash = hash
		}
		if err := cn.send(ctx, &agentv1.Frame{Body: &agentv1.Frame_Snapshot{Snapshot: s}}); err != nil {
			return fmt.Errorf("sending snapshot: %w", err)
		}
	}
	c.Log.InfoContext(ctx, "snapshot sent", "generation", gen, "chunks", len(chunks))
	return nil
}

// Send delivers a frame to the hub over the current tunnel. It waits for a
// snapshot being sent to finish first, so frames such as state deltas taken
// after the snapshot arrive after it.
func (c *Client) Send(ctx context.Context, f *agentv1.Frame) error {
	c.mu.Lock()
	cn := c.conn
	c.mu.Unlock()
	if cn == nil {
		return ErrNotConnected
	}
	cn.stream.Lock()
	defer cn.stream.Unlock()
	return cn.send(ctx, f)
}

// SendNow delivers a frame without waiting for a snapshot being sent: for
// frames unrelated to state order, such as MCP replies, which shouldn't
// queue behind a large snapshot.
func (c *Client) SendNow(ctx context.Context, f *agentv1.Frame) error {
	c.mu.Lock()
	cn := c.conn
	c.mu.Unlock()
	if cn == nil {
		return ErrNotConnected
	}
	return cn.send(ctx, f)
}

func (cn *conn) send(ctx context.Context, f *agentv1.Frame) error {
	cn.mu.Lock()
	defer cn.mu.Unlock()
	cn.seq++
	f.Seq, f.Origin = cn.seq, cn.id
	data, err := proto.Marshal(f)
	if err != nil {
		return err
	}
	return cn.ws.Write(ctx, websocket.MessageBinary, data)
}

func read(ctx context.Context, ws *websocket.Conn) (*agentv1.Frame, error) {
	typ, data, err := ws.Read(ctx)
	if err != nil {
		return nil, err
	}
	if typ != websocket.MessageBinary {
		return nil, errors.New("hub sent a text message")
	}
	f := &agentv1.Frame{}
	if err = proto.Unmarshal(data, f); err != nil {
		return nil, fmt.Errorf("decoding frame: %w", err)
	}
	return f, nil
}
