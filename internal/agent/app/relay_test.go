package app

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/config"
	"github.com/garymackenzie/blueprint/internal/agent/identity"
	"github.com/garymackenzie/blueprint/internal/agent/tunnel"
	"github.com/garymackenzie/blueprint/internal/pki"
)

func relayConfig(mode agentv1.AgentMode, eligible bool) config.Config {
	return config.Config{
		Mode:     mode,
		Identity: &agentv1.Identity{Fleet: "lab", Site: "bench", Node: "n1"},
		Relay:    config.Relay{Eligible: eligible, Listen: "127.0.0.1:0", MaxStreams: 4, ProbeInterval: time.Minute},
	}
}

func TestSiteRelaySetup(t *testing.T) {
	t.Parallel()
	log := slog.New(slog.DiscardHandler)
	direct := relayConfig(agentv1.AgentMode_AGENT_MODE_NODE, true)
	direct.Relay.Direct = true
	if setupSiteRelay(direct, true, &tunnel.Client{}, log) != nil {
		t.Fatal("BP_RELAY_MODE=direct still set up a relay")
	}
	if setupSiteRelay(relayConfig(agentv1.AgentMode_AGENT_MODE_NODE, true), false, &tunnel.Client{}, log) != nil {
		t.Fatal("relay set up without a hub")
	}
	var nilRelay *siteRelay
	nilRelay.start(t.Context(), nil) // a nil relay starts nothing

	tun := &tunnel.Client{URL: "wss://hub.example:8443/v1/tunnel", Capabilities: []string{"mcp"}}
	r := setupSiteRelay(relayConfig(agentv1.AgentMode_AGENT_MODE_NODE, false), true, tun, log)
	if r == nil || r.server != nil || slices.Contains(tun.Capabilities, "relay") || tun.DialTLS == nil {
		t.Fatalf("ineligible node: relay %v, capabilities %v", r, tun.Capabilities)
	}

	tun = &tunnel.Client{URL: "wss://hub.example:8443/v1/tunnel", Capabilities: []string{"mcp"}}
	cluster := setupSiteRelay(relayConfig(agentv1.AgentMode_AGENT_MODE_CLUSTER, true), true, tun, log)
	if !cluster.always || !cluster.wanted() || cluster.server.URL != "wss://hub.example:8443/v1/relay" {
		t.Fatalf("cluster relay: always=%v want=%v url=%s", cluster.always, cluster.wanted(), cluster.server.URL)
	}
	if !slices.Contains(tun.Capabilities, "relay") || !slices.Contains(tun.Capabilities, "mcp") || tun.OnCredentials == nil {
		t.Fatalf("capabilities %v", tun.Capabilities)
	}
	for _, a := range tun.RelayAddresses() {
		if _, port, err := net.SplitHostPort(a); err != nil || port != "0" {
			t.Errorf("advertised %q", a)
		}
	}
}

func TestNodeRelayFollowsTheHub(t *testing.T) {
	t.Parallel()
	var passed []*agentv1.Frame
	tun := &tunnel.Client{URL: "wss://127.0.0.1:1/v1/tunnel", OnFrame: func(_ context.Context, f *agentv1.Frame) { passed = append(passed, f) }}
	cfg := relayConfig(agentv1.AgentMode_AGENT_MODE_NODE, true)
	cfg.Relay.Advertise = []string{"10.0.0.5:8444"}
	r := setupSiteRelay(cfg, true, tun, slog.New(slog.DiscardHandler))
	if got := tun.RelayAddresses(); !slices.Equal(got, []string{"10.0.0.5:8444"}) {
		t.Fatalf("advertised %v", got)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()

	frame := func(epoch uint64, you bool) *agentv1.Frame {
		return &agentv1.Frame{Body: &agentv1.Frame_SiteRelay{SiteRelay: &agentv1.SiteRelay{Epoch: epoch, Relay: cfg.Identity, YouAreRelay: you}}}
	}
	tun.OnFrame(ctx, frame(1, true))
	waitUntil(t, "relay listening", func() bool { return r.server.Addr() != nil })
	addr := r.server.Addr().String()
	tun.OnFrame(ctx, frame(2, false))
	waitUntil(t, "relay stopped listening", func() bool {
		var d net.Dialer
		c, err := d.DialContext(ctx, "tcp", addr)
		if err == nil {
			_ = c.Close()
		}
		return err != nil
	})
	tun.OnFrame(ctx, &agentv1.Frame{Body: &agentv1.Frame_Ack{Ack: &agentv1.Ack{}}})
	if len(passed) != 1 || passed[0].GetAck() == nil {
		t.Fatalf("frames passed on: %v", passed)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRelayURL(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"wss://hub:8443/v1/tunnel": "wss://hub:8443/v1/relay",
		"wss://hub/custom/tunnel":  "wss://hub/v1/relay",
	} {
		if got := relayURL(in); got != want {
			t.Errorf("relayURL(%q) = %q, want %q", in, got, want)
		}
	}
	if virtualInterface("eth0") || !virtualInterface("cni0") || !virtualInterface("veth1234") {
		t.Fatal("virtual interface detection")
	}
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Registration dials through the site relay's path when the hub is https,
// and never over plain http (ADR-0022).
func TestRouteRegistration(t *testing.T) {
	t.Parallel()
	log := slog.New(slog.DiscardHandler)
	routeRegistration(nil, nil, log) // no hub: nothing to route
	for _, tt := range []struct {
		hub    string
		routed bool
	}{{"https://127.0.0.1:1", true}, {"http://127.0.0.1:1", false}} {
		tun := &tunnel.Client{URL: "wss://127.0.0.1:1/v1/tunnel"}
		site := setupSiteRelay(relayConfig(agentv1.AgentMode_AGENT_MODE_NODE, false), true, tun, log)
		var dials atomic.Int32
		site.path.Dial = func(context.Context, string, string) (net.Conn, error) {
			dials.Add(1)
			return nil, errors.New("no route to the hub")
		}
		c, err := identity.NewClient(tt.hub, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		routeRegistration(&identity.Manager{Hub: c}, site, log)
		key, err := pki.NewKey()
		if err != nil {
			t.Fatal(err)
		}
		if _, err = c.Status(t.Context(), key); err == nil {
			t.Fatalf("%s: reached a hub that isn't there", tt.hub)
		}
		if got := dials.Load() > 0; got != tt.routed {
			t.Errorf("%s: dialled through the site relay's path = %v, want %v", tt.hub, got, tt.routed)
		}
	}
}
