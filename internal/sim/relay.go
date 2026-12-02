package sim

import (
	"context"
	"log/slog"
	"net/url"
	"slices"
	"sync"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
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
	c.DialContext, c.OnSessionResult = path.DialContext, path.Report
	next := c.OnFrame
	c.OnFrame = func(ctx context.Context, f *agentv1.Frame) {
		if sr := f.GetSiteRelay(); sr != nil {
			path.SetSiteRelay(sr)
			return
		}
		next(ctx, f)
	}
	if a.Mode() != agentv1.AgentMode_AGENT_MODE_CLUSTER {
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
	return &simRelay{server: srv, log: s.Log}, path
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
