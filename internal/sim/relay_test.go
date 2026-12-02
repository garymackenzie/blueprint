package sim

import (
	"context"
	"testing"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/tunnel"
)

func TestSimRelayWiring(t *testing.T) {
	t.Parallel()
	if got := relayURL("wss://hub:8443/v1/tunnel"); got != "wss://hub:8443/v1/relay" {
		t.Fatalf("relay URL %q", got)
	}
	s := &TunnelSink{TunnelURL: "wss://hub:8443/v1/tunnel"}
	if s.KillRelay("nowhere") || s.RestoreRelay(context.Background(), "nowhere") || s.Relayed() != 0 {
		t.Fatal("a sink without relays reported one")
	}
	site := NewFleet("f", 1, 1).Sites[0]
	agents := site.Agents()
	var passed []*agentv1.Frame
	for _, a := range agents {
		c := &tunnel.Client{OnFrame: func(_ context.Context, f *agentv1.Frame) { passed = append(passed, f) }}
		r, p := s.useRelay(a, c)
		if p == nil || c.DialContext == nil || c.OnSessionResult == nil {
			t.Fatal("path not wired")
		}
		isCluster := a.Mode() == agentv1.AgentMode_AGENT_MODE_CLUSTER
		if (r != nil) != isCluster || (c.OnCredentials != nil) != isCluster || (c.RelayAddresses != nil) != isCluster {
			t.Fatalf("%s: relay %v", simKey(a.Identity()), r)
		}
		if isCluster && len(c.RelayAddresses()) != 0 {
			t.Fatal("addresses before the relay listens")
		}
		c.OnFrame(context.Background(), &agentv1.Frame{Body: &agentv1.Frame_SiteRelay{SiteRelay: &agentv1.SiteRelay{Epoch: 1}}})
		c.OnFrame(context.Background(), &agentv1.Frame{Body: &agentv1.Frame_Ack{Ack: &agentv1.Ack{}}})
	}
	if len(passed) != len(agents) {
		t.Fatalf("%d frames passed on, want only the %d acks", len(passed), len(agents))
	}
}
