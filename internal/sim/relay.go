package sim

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"slices"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/identity"
	"github.com/garymackenzie/blueprint/internal/agent/relay"
	"github.com/garymackenzie/blueprint/internal/agent/tunnel"
)

// Simulated site relays (ADR-0019): with TunnelSink.Relay, each simulated
// cluster agent runs the real relay on a loopback port and the site's
// simulated node agents reach the hub through it, with the real path
// choice (the hub's SiteRelay, fallback and return). The dev fleet then
// shows about one connection per site.

// RelayTimings shortens the path's timings for tests (zero: the agent's).
type RelayTimings struct {
	ProbeInterval, MinDirect time.Duration
}

// simRelay is one simulated site's relay, which tests can kill and restore.
type simRelay struct {
	server *relay.Server
	log    *slog.Logger

	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

// run serves the relay until stop or ctx ends.
func (r *simRelay) start(ctx context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cancel != nil {
		return
	}
	if addr := r.server.Addr(); addr != nil {
		r.server.Listen = addr.String() // come back on the same port, as a restarted host would
	}
	rctx, cancel := context.WithCancel(ctx)
	r.cancel, r.done = cancel, make(chan struct{})
	go func(done chan struct{}) { // owned by r: stop cancels and waits
		defer close(done)
		if err := r.server.Run(rctx); err != nil {
			r.log.ErrorContext(rctx, "simulated relay stopped", "err", err)
		}
	}(r.done)
}

func (r *simRelay) stop() {
	r.mu.Lock()
	cancel, done := r.cancel, r.done
	r.cancel, r.done = nil, nil
	r.mu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
}

// relayURL is the gateway's relay endpoint next to its tunnel endpoint.
func relayURL(tunnelURL string) string {
	u, err := url.Parse(tunnelURL)
	if err != nil {
		return tunnelURL
	}
	u.Path = "/v1/relay"
	return u.String()
}

// useRelay wires a simulated agent's tunnel client to the site relay. For
// a cluster agent it creates the site's relay, listening on loopback, and
// returns it; a node agent follows the hub's SiteRelay.
func (s *TunnelSink) useRelay(a *Agent, c *tunnel.Client) (*simRelay, *relay.Path) {
	path := &relay.Path{
		Claimed: a.Identity(), Reconnect: c.Reconnect, Log: s.Log,
		ProbeInterval: s.RelayTimings.ProbeInterval, MinDirect: s.RelayTimings.MinDirect,
	}
	c.DialTLS, c.OnSessionResult = path.DialTLS, path.Report
	site := a.Identity().GetSite()
	next := c.OnFrame
	c.OnFrame = func(ctx context.Context, f *agentv1.Frame) {
		if sr := f.GetSiteRelay(); sr != nil {
			path.SetSiteRelay(sr)
			return
		}
		next(ctx, f)
	}
	if a.Mode() != agentv1.AgentMode_AGENT_MODE_CLUSTER {
		if s.RegisterThroughRelay || s.NoDirect {
			// A new node agent has no SiteRelay yet: it finds the site's
			// relay as it would by mDNS. (Not otherwise: node agents then
			// start direct and move to the relay when the hub names it.)
			path.Discover = func(context.Context) []string { return s.relayAddr(site) }
		}
		if s.NoDirect {
			path.Dial = s.noDirectDial()
		}
		return nil, path
	}
	srv := &relay.Server{URL: relayURL(s.TunnelURL), RootCAs: c.RootCAs, Listen: "127.0.0.1:0", Version: "bp-sim", Log: s.Log, MinBackoff: s.MinBackoff}
	c.OnCredentials = srv.SetCredentials
	if !slices.Contains(c.Capabilities, "relay") {
		c.Capabilities = append(c.Capabilities, "relay")
	}
	c.RelayAddresses = func() []string {
		if addr := srv.Addr(); addr != nil {
			return []string{addr.String()}
		}
		return nil
	}
	path.SetLocal(srv.DialLocal, srv.Ready)
	path.SetLocalRegistration(srv.DialRegistration)
	return &simRelay{server: srv, log: s.Log}, path
}

// relayAddr is a site's relay LAN address, once it listens.
func (s *TunnelSink) relayAddr(site string) []string {
	s.mu.Lock()
	r := s.relays[site]
	s.mu.Unlock()
	if r == nil {
		return nil
	}
	if addr := r.server.Addr(); addr != nil {
		return []string{addr.String()}
	}
	return nil
}

// noDirectDial dials anything but the hub: its API and gateway addresses
// are refused, so only the relay reaches it (NoDirect).
func (s *TunnelSink) noDirectDial() func(ctx context.Context, network, addr string) (net.Conn, error) {
	hub := map[string]bool{}
	for _, raw := range []string{s.HubURL, s.TunnelURL} {
		if u, err := url.Parse(raw); err == nil {
			port := u.Port()
			if port == "" {
				port = "443"
			}
			hub[net.JoinHostPort(u.Hostname(), port)] = true
		}
	}
	d := &net.Dialer{Timeout: 5 * time.Second}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if hub[addr] {
			s.blocked.Add(1)
			return nil, fmt.Errorf("simulated site: no route to the hub at %s", addr)
		}
		return d.DialContext(ctx, network, addr)
	}
}

// registrationHub is the identity client an agent registers and renews
// with: shared, or with RegisterThroughRelay its own, dialling through its
// relay path (ADR-0022) within the same concurrency limit.
func (s *TunnelSink) registrationHub(shared *limitedHub, path *relay.Path) (identity.Hub, error) {
	if !s.RegisterThroughRelay || path == nil {
		return shared, nil
	}
	c, err := identity.NewClient(s.HubURL, s.HubCA, s.AllowInsecure)
	if err != nil {
		return nil, err
	}
	if !c.UseRoute(path) {
		return nil, fmt.Errorf("registration through the relay needs an https hub URL without a proxy, got %s", s.HubURL)
	}
	return &limitedHub{Hub: c, slots: shared.slots}, nil
}

// startRelays starts the simulated sites' relays, and their agents' path
// probes in g; the returned func stops the relays.
func startRelays(ctx context.Context, g *errgroup.Group, relays map[string]*simRelay, paths map[string]*relay.Path) func() {
	for _, r := range relays {
		r.start(ctx)
	}
	for _, p := range paths {
		g.Go(func() error { return p.Run(ctx) })
	}
	return func() {
		for _, r := range relays {
			r.stop()
		}
	}
}

// registrationHubs is what each agent registers and renews with.
func (s *TunnelSink) registrationHubs(shared *limitedHub, agents []*Agent, paths map[string]*relay.Path) ([]identity.Hub, error) {
	hubs := make([]identity.Hub, len(agents))
	for i, a := range agents {
		h, err := s.registrationHub(shared, paths[simKey(a.Identity())])
		if err != nil {
			return nil, err
		}
		hubs[i] = h
	}
	return hubs, nil
}

// BlockedDials counts direct dials to the hub refused by NoDirect.
func (s *TunnelSink) BlockedDials() uint64 { return s.blocked.Load() }

// RenewNow makes every simulated agent that is waiting to renew its
// certificate renew now, instead of after half its 7-day life (tests).
func (s *TunnelSink) RenewNow() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.renew != nil {
		close(s.renew)
	}
	s.renew = make(chan struct{})
}

// sleep is the identity managers' wait: as asked, except that a wait of an
// hour or more (until the next renewal) also ends at RenewNow.
func (s *TunnelSink) sleep(ctx context.Context, d time.Duration) error {
	var renew <-chan struct{}
	if d >= time.Hour {
		s.mu.Lock()
		if s.renew == nil {
			s.renew = make(chan struct{})
		}
		renew = s.renew
		s.mu.Unlock()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
	case <-renew:
	}
	return nil
}

// KillRelay stops a simulated site's relay, as if its host died (chaos
// tests). It reports whether the site has one.
func (s *TunnelSink) KillRelay(site string) bool {
	s.mu.Lock()
	r := s.relays[site]
	s.mu.Unlock()
	if r == nil {
		return false
	}
	r.stop()
	return true
}

// RestoreRelay starts a killed relay again.
func (s *TunnelSink) RestoreRelay(ctx context.Context, site string) bool {
	s.mu.Lock()
	r := s.relays[site]
	s.mu.Unlock()
	if r == nil {
		return false
	}
	r.start(ctx)
	return true
}

// Relayed counts agents whose tunnel goes through a relay (in process or
// on the LAN) right now.
func (s *TunnelSink) Relayed() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for k, p := range s.paths {
		if s.clients[k].Connected() && p.Via() != relay.RouteDirect && p.Via() != "" {
			n++
		}
	}
	return n
}

// waitListening waits until the relay listens (or ctx ends).
func waitListening(ctx context.Context, r *simRelay) {
	t := time.NewTicker(10 * time.Millisecond)
	defer t.Stop()
	for r.server.Addr() == nil {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
