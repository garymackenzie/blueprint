package relay

import (
	"context"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	relayv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/relay/v1alpha1"
)

// regGreeting dials for registration and returns the first bytes received.
func regGreeting(t *testing.T, p *Path, hub string) string {
	t.Helper()
	c, err := p.DialRegistration(t.Context(), "tcp", hub)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 6)
	n, _ := io.ReadAtLeast(c, buf, 5)
	return string(buf[:n])
}

func deadAddr(t *testing.T) string {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

// Registration follows the tunnel's route, falls through to the other kind
// within a dial, and starts with the other kind after a failure (ADR-0022).
func TestRegistrationRoute(t *testing.T) {
	t.Parallel()
	r, hub := newLANRelay(t), directHub(t)
	h := newPath(r.addr())

	// No tunnel yet (a new agent): the relay first, asked for a registration.
	if got := regGreeting(t, h.p, hub); got != "relay" {
		t.Fatalf("new agent went %q, want the relay", got)
	}
	if r.lastPurpose() != relayv1.StreamPurpose_STREAM_PURPOSE_REGISTRATION {
		t.Fatalf("relay asked for %v", r.lastPurpose())
	}
	// A failure below HTTP through the relay: the next dial goes direct.
	h.p.RegistrationUnreachable()
	if got := regGreeting(t, h.p, hub); got != "direct" {
		t.Fatalf("after a relay failure went %q, want direct", got)
	}
	// And after a direct failure, back to the relay.
	h.p.RegistrationUnreachable()
	if got := regGreeting(t, h.p, hub); got != "relay" {
		t.Fatalf("after a direct failure went %q, want the relay", got)
	}

	// The tunnel is direct: registration goes direct first too.
	h2 := newPath(r.addr())
	h2.p.setVia(RouteDirect)
	if got := regGreeting(t, h2.p, hub); got != "direct" {
		t.Fatalf("direct tunnel: registration went %q", got)
	}
	// Direct unreachable: the relay in the same dial.
	if got := regGreeting(t, h2.p, deadAddr(t)); got != "relay" {
		t.Fatalf("direct unreachable: went %q, want the relay", got)
	}
}

func TestRegistrationRouteSkipsUnusableRelays(t *testing.T) {
	t.Parallel()
	hub := directHub(t)
	for name, tweak := range map[string]func(*lanRelay){
		"refused (hub doesn't take them)": func(r *lanRelay) { r.set(relayv1.LanReply_STATUS_REFUSED) },
		"not blind":                       func(r *lanRelay) { r.mu.Lock(); r.trust = agentv1.RelayTrust_RELAY_TRUST_TRUSTED; r.mu.Unlock() },
	} {
		r := newLANRelay(t)
		tweak(r)
		h := newPath(r.addr())
		if got := regGreeting(t, h.p, hub); got != "direct" {
			t.Errorf("%s: went %q, want direct", name, got)
		}
	}
	// Direct mode never uses a relay.
	r := newLANRelay(t)
	h := newPath(r.addr())
	h.p.Direct = true
	if got, opens := regGreeting(t, h.p, hub), fst(r.counts()); got != "direct" || opens != 0 {
		t.Fatalf("direct mode went %q (%d relay opens)", got, opens)
	}
}

// This agent's own relay comes first, when it is up.
func TestRegistrationRouteLocal(t *testing.T) {
	t.Parallel()
	hub := directHub(t)
	h := newPath()
	ready := atomic.Bool{}
	local := func(context.Context, string, string) (net.Conn, error) {
		a, b := net.Pipe()
		go func() { _, _ = b.Write([]byte("local")); _ = b.Close() }()
		return a, nil
	}
	h.p.SetLocal(local, ready.Load)
	h.p.SetLocalRegistration(local)
	if got := regGreeting(t, h.p, hub); got != "direct" {
		t.Fatalf("local relay down: went %q", got)
	}
	ready.Store(true)
	if got := regGreeting(t, h.p, hub); got != "local" {
		t.Fatalf("local relay up: went %q", got)
	}
}
