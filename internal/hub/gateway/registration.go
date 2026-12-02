package gateway

import (
	"context"
	"net"
	"sync"
	"time"

	relayv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/relay/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/protocol/relaymux"
)

// RegistrationBackend serves registration streams (ADR-0022): an agent's
// own HTTPS to the hub's registration API, which a relay carries blind.
type RegistrationBackend interface {
	// ServeRegistration takes conn, a registration stream that via (an
	// authenticated relay tunnel) carried. It closes conn when done, and
	// may return before then. The gateway closes conn itself when its
	// lifetime ends or the relay tunnel closes.
	ServeRegistration(ctx context.Context, conn net.Conn, via Conn)
}

func registrationDefaults(cfg *Config) {
	if cfg.RelayMaxRegistration <= 0 {
		cfg.RelayMaxRegistration = 8
	}
	if cfg.RelayRegistrationLifetime <= 0 {
		cfg.RelayRegistrationLifetime = 2 * time.Minute
	}
}

// registrationConn is a registration stream as a backend sees it.
// Closing it frees its place in the relay tunnel's registration budget.
type registrationConn struct {
	*relaymux.Stream
	once  sync.Once
	done  func()
	timer *time.Timer
}

// Close implements net.Conn.
func (c *registrationConn) Close() error {
	err := c.Stream.Close()
	c.once.Do(func() {
		c.timer.Stop()
		c.done()
	})
	return err
}

// serveRegistration hands a registration stream to the backend, within the
// relay tunnel's own registration budget. The budget is separate from the
// tunnels' handshake budget, so a flood of registrations can't hold up
// node agents reconnecting. It returns when the stream has ended.
func (g *Gateway) serveRegistration(ctx context.Context, rt *relayTunnel, s *relaymux.Stream) {
	if s.OpenFrame().GetVouch() != nil { // deliverRelay closes the tunnel first; never vouch here
		_ = s.CloseWith(relayv1.Close_CODE_REFUSED, "a registration stream can't be vouched for")
		return
	}
	switch {
	case g.cfg.Registration == nil:
		_ = s.CloseWith(relayv1.Close_CODE_REFUSED, "the hub doesn't accept registration through relays")
		return
	case int(rt.registering.Add(1)) > g.cfg.RelayMaxRegistration:
		rt.registering.Add(-1)
		_ = s.CloseWith(relayv1.Close_CODE_REFUSED, "too many registration streams")
		return
	}
	c := &registrationConn{Stream: s, done: func() { rt.registering.Add(-1) }}
	c.timer = time.AfterFunc(g.cfg.RelayRegistrationLifetime, func() {
		_ = s.CloseWith(relayv1.Close_CODE_REFUSED, "registration stream lifetime reached")
	})
	defer func() { _ = c.Close() }()
	g.cfg.Logger.DebugContext(ctx, "registration stream through relay", "relay", identityKey(rt.info.Identity), "stream", s.ID(), "lan", s.OpenFrame().GetLanRemote())
	g.cfg.Registration.ServeRegistration(ctx, c, rt.info)
	select { // the backend may hand the stream on and return
	case <-s.Done():
	case <-ctx.Done():
	}
}
