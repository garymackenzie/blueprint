package relay

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"slices"
	"sync"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	relayv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/relay/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/tunnel"
	"github.com/garymackenzie/blueprint/internal/pki"
)

// Path timings (ADR-0019 §6).
const (
	// DefaultProbeInterval is how often a directly connected agent checks
	// whether the relay is back.
	DefaultProbeInterval = time.Minute
	// minDirect is how long an agent that fell back stays direct at least.
	minDirect = 2 * time.Minute
	// retryJitter spreads the one retry of an unreachable relay.
	retryJitter = 5 * time.Second
	// fallbackJitter spreads a site's agents going direct, so a dead relay
	// doesn't send them all at the hub at once.
	fallbackJitter = 30 * time.Second
	// probesToReturn is how many ready answers in a row bring an agent back.
	probesToReturn = 2
	lanDialTimeout = 5 * time.Second
)

// Route names for Via.
const (
	RouteDirect = "direct"
	RouteLocal  = "local"
)

var errNotReady = errors.New("relay not ready")

// Path decides how an agent's tunnel reaches the hub: through the site
// relay or directly. Its DialContext is the tunnel's, its Report the
// tunnel's OnSessionResult. The relay is tried first when one is known;
// after it fails twice in a row the agent goes direct (after a random
// delay) and stays direct for at least two minutes, then returns once the
// relay answers two probes in a row, or at once when the hub names a new
// relay. Relay addresses are hints only: the hub handshake decides.
type Path struct {
	// Configured relay addresses (BP_RELAY_ADDR), tried before the hub's.
	Configured []string
	// Direct turns the relay off (BP_RELAY_MODE=direct).
	Direct bool
	// BlindOnly refuses trusted relays (BP_RELAY_TRUST=never): this agent
	// is never vouched for, only carried end to end.
	BlindOnly bool
	// Claimed is the identity sent in the preamble, for the relay's logs.
	Claimed *agentv1.Identity
	// ProbeInterval is how often a direct agent probes the relay (default 1m).
	ProbeInterval time.Duration
	// MinDirect is how long an agent that fell back stays direct at least
	// (default 2m).
	MinDirect time.Duration
	// Reconnect makes the tunnel reconnect now (tunnel.Client.Reconnect).
	Reconnect func()
	// Discover, if set, finds relays when none is configured or named by
	// the hub (mDNS, Discoverer.Find). Its answers are hints like any other.
	Discover func(ctx context.Context) []string
	Log      *slog.Logger

	// Replaceable in tests.
	Now    func() time.Time
	Sleep  func(ctx context.Context, d time.Duration) error
	Jitter func(max time.Duration) time.Duration
	Dial   func(ctx context.Context, network, addr string) (net.Conn, error)

	mu         sync.Mutex
	advertised []string // from the hub's SiteRelay
	epoch      uint64
	local      func(ctx context.Context, network, addr string) (net.Conn, error)
	localReady func() bool
	localReg   func(ctx context.Context, network, addr string) (net.Conn, error)
	// regVia is the route of the last registration dial; regAvoid the kind
	// (direct or relay) the next one tries last, after a failure.
	regVia, regAvoid string
	fails            int  // relay failures in a row
	down             bool // fell back: direct until the relay answers probes again
	downSince        time.Time
	probesOK         int
	via              string // the route of the current or last connection
	once             sync.Once
}

func (p *Path) init() {
	p.once.Do(func() {
		if p.ProbeInterval <= 0 {
			p.ProbeInterval = DefaultProbeInterval
		}
		if p.MinDirect <= 0 {
			p.MinDirect = minDirect
		}
		if p.Log == nil {
			p.Log = slog.New(slog.DiscardHandler)
		}
		if p.Now == nil {
			p.Now = time.Now
		}
		if p.Sleep == nil {
			p.Sleep = func(ctx context.Context, d time.Duration) error {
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
		if p.Jitter == nil {
			p.Jitter = func(max time.Duration) time.Duration { return time.Duration(rand.Int64N(int64(max) + 1)) } //nolint:gosec // jitter
		}
		if p.Dial == nil {
			d := &net.Dialer{Timeout: lanDialTimeout, KeepAliveConfig: keepAlive}
			p.Dial = d.DialContext
		}
	})
}

// Via is the route of the current (or last) connection: RouteDirect,
// RouteLocal or a relay address.
func (p *Path) Via() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.via
}

// SetLocal makes an in-process relay the preferred route (this agent is
// the relay); nil removes it.
func (p *Path) SetLocal(dial func(ctx context.Context, network, addr string) (net.Conn, error), ready func() bool) {
	p.mu.Lock()
	p.local, p.localReady = dial, ready
	p.mu.Unlock()
}

// SetLocalRegistration makes an in-process relay's registration streams
// (Server.DialRegistration) the preferred route for registration while it
// is ready (SetLocal's ready); nil removes it.
func (p *Path) SetLocalRegistration(dial func(ctx context.Context, network, addr string) (net.Conn, error)) {
	p.mu.Lock()
	p.localReg = dial
	p.mu.Unlock()
}

// SetSiteRelay takes the hub's SiteRelay. A newer epoch replaces the
// advertised addresses; an agent that is direct, or on a relay no longer
// named, reconnects so it moves to the new relay.
func (p *Path) SetSiteRelay(sr *agentv1.SiteRelay) {
	p.init()
	p.mu.Lock()
	if sr.GetEpoch() <= p.epoch {
		p.mu.Unlock()
		return
	}
	p.epoch = sr.GetEpoch()
	p.advertised = nil
	if sr.GetRelay() != nil && !sr.GetYouAreRelay() {
		p.advertised = slices.Clone(sr.GetAddresses())
	}
	moved := p.via != RouteLocal && (p.via == RouteDirect && len(p.advertised) > 0 ||
		p.via != RouteDirect && p.via != "" && !slices.Contains(p.Configured, p.via) && !slices.Contains(p.advertised, p.via))
	if moved {
		p.down, p.fails, p.probesOK = false, 0, 0
	}
	p.mu.Unlock()
	p.Log.Info("site relay assignment", "epoch", sr.GetEpoch(), "relay", sr.GetRelay().String(), "addresses", sr.GetAddresses(),
		"you_are_relay", sr.GetYouAreRelay(), "trust", sr.GetTrust().String())
	if moved && p.Reconnect != nil {
		p.Reconnect()
	}
}

// addresses is where to look for a relay, configured first.
func (p *Path) addresses() []string {
	out := slices.Clone(p.Configured)
	for _, a := range p.advertised {
		if !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	return out
}

// DialContext opens the tunnel's connection: through the relay when one is
// known and usable, else directly to addr.
func (p *Path) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	p.init()
	p.mu.Lock()
	local, ready := p.local, p.localReady
	addrs, down, fails := p.addresses(), p.down, p.fails
	p.mu.Unlock()
	if !p.Direct && local != nil && ready != nil && ready() {
		if c, err := local(ctx, network, addr); err == nil {
			p.setVia(RouteLocal)
			return c, nil
		}
	}
	if !p.Direct && local == nil && !down {
		if len(addrs) == 0 && p.Discover != nil {
			addrs = p.Discover(ctx)
		}
		if len(addrs) > 0 {
			c, err := p.tryRelays(ctx, addrs, fails)
			if c != nil || err != nil {
				return c, err
			}
		}
	}
	p.setVia(RouteDirect)
	return p.Dial(ctx, network, addr)
}

// tryRelays tries the relays twice (the retry after a random delay). If
// none works it marks the relay down and waits a random fallback delay,
// returning no connection and no error: the caller goes direct.
func (p *Path) tryRelays(ctx context.Context, addrs []string, fails int) (net.Conn, error) {
	for try := 0; try < 2; try++ {
		if try > 0 || fails > 0 {
			if err := p.Sleep(ctx, p.Jitter(retryJitter)); err != nil {
				return nil, err
			}
		}
		for _, a := range addrs {
			c, err := p.dialRelay(ctx, a)
			if err == nil {
				p.setVia(a)
				return c, nil
			}
			p.Log.DebugContext(ctx, "relay not usable", "relay", a, "err", err)
		}
	}
	p.fallBack("relay unreachable")
	return nil, p.Sleep(ctx, p.Jitter(fallbackJitter))
}

func (p *Path) setVia(v string) {
	p.mu.Lock()
	p.via = v
	p.mu.Unlock()
}

func (p *Path) fallBack(why string) {
	p.mu.Lock()
	already := p.down
	p.down, p.downSince, p.probesOK = true, p.Now(), 0
	p.mu.Unlock()
	if !already {
		p.Log.Warn("site relay unusable: connecting to the hub directly", "reason", why)
	}
}

// Report takes how a tunnel session ended (tunnel.Client.OnSessionResult).
// A session through a LAN relay that the hub didn't end counts against the
// relay; two in a row and the agent goes direct.
func (p *Path) Report(r tunnel.SessionResult) {
	p.init()
	p.mu.Lock()
	viaRelay := p.via != "" && p.via != RouteDirect && p.via != RouteLocal
	switch {
	case !viaRelay:
	case r.HubClosed:
		p.fails = 0
	case r.Established:
		p.fails = 1 // the relay dropped a working session: retry it once
	default:
		p.fails++
	}
	failed := viaRelay && p.fails >= 2
	p.mu.Unlock()
	if failed {
		p.fallBack("the hub handshake failed through the relay")
	}
}

// Run probes the relay while the agent is direct, and moves it back once
// the relay answers probesToReturn probes in a row after minDirect. It
// returns when ctx ends.
func (p *Path) Run(ctx context.Context) error {
	p.init()
	for {
		d := p.ProbeInterval - p.ProbeInterval/10 + p.Jitter(p.ProbeInterval/5)
		if err := p.Sleep(ctx, d); err != nil {
			return nil //nolint:nilerr // stopping
		}
		p.probeOnce(ctx)
	}
}

// probeOnce runs one probe round.
func (p *Path) probeOnce(ctx context.Context) {
	p.mu.Lock()
	local, ready := p.local, p.localReady
	addrs := p.addresses()
	waiting := p.via == RouteDirect && (p.down || (local != nil && ready != nil))
	early := p.down && p.Now().Sub(p.downSince) < p.MinDirect
	p.mu.Unlock()
	if p.Direct || !waiting || early {
		return
	}
	ok := false
	if local != nil {
		ok = ready != nil && ready()
	} else {
		if len(addrs) == 0 && p.Discover != nil {
			addrs = p.Discover(ctx)
		}
		for _, a := range addrs {
			if p.probe(ctx, a) == nil {
				ok = true
				break
			}
		}
	}
	p.mu.Lock()
	if ok {
		p.probesOK++
	} else {
		p.probesOK = 0
	}
	back := p.probesOK >= probesToReturn
	if back {
		p.down, p.fails, p.probesOK = false, 0, 0
	}
	p.mu.Unlock()
	if back {
		p.Log.InfoContext(ctx, "site relay is back: reconnecting through it")
		if p.Reconnect != nil {
			p.Reconnect()
		}
	}
}

// dialRelay connects to a relay and completes the preamble.
func (p *Path) dialRelay(ctx context.Context, addr string) (net.Conn, error) {
	c, br, trust, err := p.lanOpen(ctx, addr, &relayv1.LanOpen{Claimed: p.Claimed, BlindOnly: p.BlindOnly})
	if err != nil {
		return nil, err
	}
	return &bufConn{Conn: c, r: br, trusted: trust == agentv1.RelayTrust_RELAY_TRUST_TRUSTED}, nil
}

// probe asks a relay whether it is ready.
func (p *Path) probe(ctx context.Context, addr string) error {
	c, _, _, err := p.lanOpen(ctx, addr, &relayv1.LanOpen{Claimed: p.Claimed, Probe: true, BlindOnly: p.BlindOnly})
	if err == nil {
		_ = c.Close()
	}
	return err
}

func (p *Path) lanOpen(ctx context.Context, addr string, open *relayv1.LanOpen) (net.Conn, *bufio.Reader, agentv1.RelayTrust, error) {
	none := agentv1.RelayTrust_RELAY_TRUST_UNSPECIFIED
	dctx, cancel := context.WithTimeout(ctx, lanDialTimeout)
	defer cancel()
	c, err := p.Dial(dctx, "tcp", addr)
	if err != nil {
		return nil, nil, none, err
	}
	_ = c.SetDeadline(time.Now().Add(lanDialTimeout))
	br := bufio.NewReaderSize(c, 512)
	reply, err := func() (*relayv1.LanReply, error) {
		if werr := WriteOpen(c, open); werr != nil {
			return nil, werr
		}
		return ReadReply(br)
	}()
	if err == nil && reply.GetStatus() != relayv1.LanReply_STATUS_READY {
		err = fmt.Errorf("%w: %s %s", errNotReady, reply.GetStatus(), reply.GetMessage())
	}
	if err == nil {
		switch t := reply.GetTrust(); {
		case t == agentv1.RelayTrust_RELAY_TRUST_BLIND:
		case t == agentv1.RelayTrust_RELAY_TRUST_TRUSTED && !p.BlindOnly:
		default:
			err = fmt.Errorf("%w: relay offers %s, which this agent doesn't use", errNotReady, t)
		}
	}
	if err != nil {
		_ = c.Close()
		return nil, nil, none, err
	}
	_ = c.SetDeadline(time.Time{})
	return c, br, reply.GetTrust(), nil
}

// bufConn reads what the preamble reader buffered before the connection.
// trusted is set when the relay will vouch for this agent: TLS then goes
// to the relay, not the hub (DialTLS).
type bufConn struct {
	net.Conn
	r       *bufio.Reader
	trusted bool
}

func (c *bufConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// DialTLS opens the tunnel's connection with its TLS (the tunnel's
// DialTLS): to the hub, through a blind relay or directly; or, when a
// trusted relay will vouch for this agent, to the relay, which must prove
// it is a cluster agent of this agent's fleet and site (ADR-0019 §3).
func (p *Path) DialTLS(ctx context.Context, network, addr string, hub *tls.Config) (net.Conn, error) {
	c, err := p.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	cfg := hub
	if bc, ok := c.(*bufConn); ok && bc.trusted {
		cfg = p.relayTLS(hub)
	}
	tc := tls.Client(c, cfg)
	if err = tc.HandshakeContext(ctx); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("TLS with %s: %w", p.Via(), err)
	}
	return tc, nil
}

// relayTLS is the TLS configuration for a trusted relay: the agent's own
// client certificate, and the relay's endorsed serving certificate checked
// against the agent's own Blueprint CA instead of web PKI.
func (p *Path) relayTLS(hub *tls.Config) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS13, ServerName: pki.RelayServerName, NextProtos: []string{"http/1.1"},
		GetClientCertificate: hub.GetClientCertificate,
		// The relay's certificate isn't from a public CA: VerifyConnection
		// checks its endorsement instead.
		InsecureSkipVerify: true, //nolint:gosec // verified by VerifyConnection below
		VerifyConnection: func(cs tls.ConnectionState) error {
			own, err := hub.GetClientCertificate(nil)
			if err != nil || own == nil || len(cs.PeerCertificates) == 0 {
				return errors.New("relay TLS: missing certificates")
			}
			chain := make([]*x509.Certificate, 0, len(own.Certificate))
			for _, der := range own.Certificate {
				cert, perr := x509.ParseCertificate(der)
				if perr != nil {
					return perr
				}
				chain = append(chain, cert)
			}
			id, err := pki.VerifyRelayServingCert(cs.PeerCertificates[0], pki.Anchors(chain), time.Now())
			if err != nil {
				return err
			}
			if id.GetFleet() != p.Claimed.GetFleet() || id.GetSite() != p.Claimed.GetSite() {
				return fmt.Errorf("%w: relay %s/%s is not at this site", pki.ErrNotEndorsed, id.GetFleet(), id.GetSite())
			}
			return nil
		},
	}
}

// Registration route kinds (ADR-0022).
const (
	regDirect = "direct"
	regRelay  = "relay"
)

// DialRegistration dials for the registration client (identity.Client): a
// plain connection over which the client runs its own HTTPS to the hub,
// through this agent's own relay, the site relay (always blind) or
// directly. It follows the tunnel: direct first while the tunnel is
// direct, else the relay first. A route that fails to connect, or a relay
// that isn't ready to carry a registration blind, is skipped for the next
// in the same dial. RegistrationUnreachable makes the next dial try the
// kind just used last. Its state is apart from the tunnel's: a relay that
// can't carry registration doesn't send the tunnel direct.
func (p *Path) DialRegistration(ctx context.Context, network, addr string) (net.Conn, error) {
	p.init()
	direct := func() (net.Conn, error) {
		c, err := p.Dial(ctx, network, addr)
		if err == nil {
			p.setRegVia(RouteDirect)
		}
		return c, err
	}
	if p.Direct {
		return direct()
	}
	p.mu.Lock()
	localReg, ready, addrs := p.localReg, p.localReady, p.addresses()
	directFirst := p.via == RouteDirect
	switch p.regAvoid {
	case regDirect:
		directFirst = false
	case regRelay:
		directFirst = true
	}
	p.mu.Unlock()
	relayed := func() (net.Conn, error) {
		if localReg != nil && ready != nil && ready() {
			if c, err := localReg(ctx, network, addr); err == nil {
				p.setRegVia(RouteLocal)
				return c, nil
			}
		}
		if len(addrs) == 0 && localReg == nil && p.Discover != nil {
			addrs = p.Discover(ctx)
		}
		last := errNotReady
		for _, a := range addrs {
			c, err := p.dialRegistrationRelay(ctx, a)
			if err == nil {
				p.setRegVia(a)
				return c, nil
			}
			last = err
			p.Log.DebugContext(ctx, "relay can't carry registration", "relay", a, "err", err)
		}
		return nil, last
	}
	order := []func() (net.Conn, error){relayed, direct}
	if directFirst {
		order = []func() (net.Conn, error){direct, relayed}
	}
	var errs []error
	for _, try := range order {
		c, err := try()
		if err == nil {
			return c, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		errs = append(errs, err)
	}
	return nil, errors.Join(errs...)
}

// RegistrationUnreachable reports that a registration request on the last
// dialled route failed below HTTP, or was misdirected: the next dial tries
// that kind of route last.
func (p *Path) RegistrationUnreachable() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.regVia == RouteDirect {
		p.regAvoid = regDirect
	} else if p.regVia != "" {
		p.regAvoid = regRelay
	}
}

func (p *Path) setRegVia(v string) {
	p.mu.Lock()
	p.regVia = v
	p.mu.Unlock()
}

// dialRegistrationRelay asks a relay to carry a registration, which it must
// do blind.
func (p *Path) dialRegistrationRelay(ctx context.Context, addr string) (net.Conn, error) {
	c, br, trust, err := p.lanOpen(ctx, addr, &relayv1.LanOpen{
		Claimed: p.Claimed, BlindOnly: true, Purpose: relayv1.StreamPurpose_STREAM_PURPOSE_REGISTRATION,
	})
	if err != nil {
		return nil, err
	}
	if trust != agentv1.RelayTrust_RELAY_TRUST_BLIND {
		_ = c.Close()
		return nil, fmt.Errorf("%w: relay would carry a registration %s, not blind", errNotReady, trust)
	}
	return &bufConn{Conn: c, r: br}, nil
}
