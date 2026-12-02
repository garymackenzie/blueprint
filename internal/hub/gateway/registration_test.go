package gateway

import (
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	relayv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/relay/v1alpha1"
)

// echoBackend is a RegistrationBackend that echoes each stream and records
// the relay that carried it.
type echoBackend struct {
	mu   sync.Mutex
	via  []*agentv1.Identity
	hold bool // keep streams open without reading
}

func (b *echoBackend) ServeRegistration(_ context.Context, conn net.Conn, via Conn) {
	b.mu.Lock()
	b.via = append(b.via, via.Identity)
	hold := b.hold
	b.mu.Unlock()
	if hold {
		return // the gateway still closes it at its lifetime
	}
	go func() { // ends when the stream does
		defer func() { _ = conn.Close() }()
		_, _ = io.Copy(conn, conn)
	}()
}

func (b *echoBackend) seen() []*agentv1.Identity {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.via
}

func registrationOpen() *relayv1.Open {
	return &relayv1.Open{LanRemote: "10.0.0.9:50000", Purpose: relayv1.StreamPurpose_STREAM_PURPOSE_REGISTRATION}
}

func (h *harness) relayRegistering() int {
	h.gw.mu.Lock()
	defer h.gw.mu.Unlock()
	n := 0
	for _, rt := range h.gw.relays {
		n += int(rt.registering.Load())
	}
	return n
}

func TestRegistrationStreams(t *testing.T) {
	t.Parallel()
	b := &echoBackend{}
	h := newHarness(t, time.Second, func(c *Config) { c.Registration = b })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	relay := h.newAgent(h.ca, "relay", true)
	r, _, err := h.openRelay(ctx, relay)
	if err != nil {
		t.Fatal(err)
	}
	if !r.ack.GetRegistration() {
		t.Fatal("RelayHelloAck.registration = false with a backend")
	}
	s, err := r.mux.Open(ctx, registrationOpen())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 4)
	if _, err = io.ReadFull(s, got); err != nil || string(got) != "ping" {
		t.Fatalf("echo = %q, %v", got, err)
	}
	if via := b.seen(); len(via) != 1 || !sameIdentity(via[0], relay.id) {
		t.Fatalf("backend saw via %v, want the relay %v", via, relay.id)
	}
	if h.relayPending() != 0 {
		t.Fatal("a registration stream took a tunnel handshake place")
	}
	_ = s.Close()
	waitFor(t, func() bool { return h.relayRegistering() == 0 })
}

func TestRegistrationStreamRefusals(t *testing.T) {
	t.Parallel()
	subCtx := func(t *testing.T) context.Context {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		t.Cleanup(cancel)
		return ctx
	}

	t.Run("no backend", func(t *testing.T) {
		t.Parallel()
		ctx := subCtx(t)
		h := newHarness(t, time.Second)
		r, _, err := h.openRelay(ctx, h.newAgent(h.ca, "relay", true))
		if err != nil {
			t.Fatal(err)
		}
		if r.ack.GetRegistration() {
			t.Fatal("RelayHelloAck.registration = true without a backend")
		}
		s, err := r.mux.Open(ctx, registrationOpen())
		if err != nil {
			t.Fatal(err)
		}
		closedWith(t, s, relayv1.Close_CODE_REFUSED)
	})

	t.Run("over the limit, and its place comes back", func(t *testing.T) {
		t.Parallel()
		ctx := subCtx(t)
		b := &echoBackend{}
		h := newHarness(t, time.Second, func(c *Config) { c.Registration = b; c.RelayMaxRegistration = 1 })
		r, _, err := h.openRelay(ctx, h.newAgent(h.ca, "relay", true))
		if err != nil {
			t.Fatal(err)
		}
		first, err := r.mux.Open(ctx, registrationOpen())
		if err != nil {
			t.Fatal(err)
		}
		waitFor(t, func() bool { return h.relayRegistering() == 1 })
		second, err := r.mux.Open(ctx, registrationOpen())
		if err != nil {
			t.Fatal(err)
		}
		closedWith(t, second, relayv1.Close_CODE_REFUSED)
		_ = first.Close()
		waitFor(t, func() bool { return h.relayRegistering() == 0 })
		third, err := r.mux.Open(ctx, registrationOpen())
		if err != nil {
			t.Fatal(err)
		}
		waitFor(t, func() bool { return len(b.seen()) == 2 })
		_ = third.Close()
	})

	t.Run("lifetime", func(t *testing.T) {
		t.Parallel()
		ctx := subCtx(t)
		b := &echoBackend{hold: true}
		h := newHarness(t, time.Second, func(c *Config) { c.Registration = b; c.RelayRegistrationLifetime = 200 * time.Millisecond })
		r, _, err := h.openRelay(ctx, h.newAgent(h.ca, "relay", true))
		if err != nil {
			t.Fatal(err)
		}
		s, err := r.mux.Open(ctx, registrationOpen())
		if err != nil {
			t.Fatal(err)
		}
		closedWith(t, s, relayv1.Close_CODE_REFUSED)
		waitFor(t, func() bool { return h.relayRegistering() == 0 })
	})

	t.Run("unknown purpose", func(t *testing.T) {
		t.Parallel()
		ctx := subCtx(t)
		h := newHarness(t, time.Second, func(c *Config) { c.Registration = &echoBackend{} })
		r, _, err := h.openRelay(ctx, h.newAgent(h.ca, "relay", true))
		if err != nil {
			t.Fatal(err)
		}
		s, err := r.mux.Open(ctx, &relayv1.Open{Purpose: relayv1.StreamPurpose(7)})
		if err != nil {
			t.Fatal(err)
		}
		closedWith(t, s, relayv1.Close_CODE_REFUSED)
	})

	t.Run("vouched registration closes the relay tunnel", func(t *testing.T) {
		t.Parallel()
		ctx := subCtx(t)
		h := newHarness(t, time.Second, func(c *Config) { c.Registration = &echoBackend{} })
		cluster := h.newCluster("site-a", "c1")
		r, _, err := h.openRelay(ctx, cluster)
		if err != nil {
			t.Fatal(err)
		}
		open := registrationOpen()
		open.Vouch = &relayv1.Vouch{Identity: cluster.id, Mode: agentv1.AgentMode_AGENT_MODE_NODE, KeyFingerprint: "x"}
		if _, err = r.mux.Open(ctx, open); err != nil {
			t.Fatal(err)
		}
		select {
		case <-r.done:
		case <-ctx.Done():
			t.Fatal("relay tunnel not closed")
		}
	})
}
