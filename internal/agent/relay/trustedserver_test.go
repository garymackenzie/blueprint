package relay

import (
	"context"
	"crypto/tls"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	relayv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/relay/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/tunnel"
	"github.com/garymackenzie/blueprint/internal/pki"
	"github.com/garymackenzie/blueprint/internal/protocol"
)

// trustedSetup runs a relay the fake hub trusts and returns a path to it.
func trustedSetup(t *testing.T) (*fakeHub, *Server, *Path) {
	t.Helper()
	hub := newFakeHub(t)
	hub.trust = agentv1.RelayTrust_RELAY_TRUST_TRUSTED
	s := startRelay(t, hub)
	waitFor(t, "relay tunnel", s.Ready)
	p := &Path{Configured: []string{s.Addr().String()}, Claimed: nodeID}
	return hub, s, p
}

func nodeTunnel(t *testing.T, hub *fakeHub, p *Path, creds tunnel.Credentials, frames chan<- *agentv1.Frame) *tunnel.Client {
	t.Helper()
	c := &tunnel.Client{
		URL: "wss://hub.invalid:8443/v1/tunnel", RootCAs: hub.roots, DialTLS: p.DialTLS, OnSessionResult: p.Report,
		MinBackoff: 20 * time.Millisecond, MaxBackoff: 50 * time.Millisecond,
		OnFrame: func(_ context.Context, f *agentv1.Frame) {
			select {
			case frames <- f:
			default:
			}
		},
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("node tunnel: %v", err)
		}
	})
	c.SetCredentials(creds)
	return c
}

func TestTrustedRelayVouchesForANode(t *testing.T) {
	t.Parallel()
	hub, s, p := trustedSetup(t)
	node := hub.creds(nodeID, agentv1.AgentMode_AGENT_MODE_NODE)
	frames := make(chan *agentv1.Frame, 4)
	c := nodeTunnel(t, hub, p, node, frames)
	waitFor(t, "node connected through the trusted relay", c.Connected)
	vs := hub.vouchList()
	fp, _ := pki.Fingerprint(node.Certificate.Leaf.PublicKey)
	if len(vs) != 1 || vs[0].GetIdentity().GetNode() != "n1" || vs[0].GetKeyFingerprint() != fp || vs[0].GetMode() != agentv1.AgentMode_AGENT_MODE_NODE {
		t.Fatalf("vouches %v", vs)
	}
	// Frames go through both ways, unchanged.
	if err := c.SendNow(t.Context(), &agentv1.Frame{Body: &agentv1.Frame_Action{Action: &agentv1.ActionEnvelope{}}}); err != nil {
		t.Fatal(err)
	}
	select {
	case f := <-frames:
		if f.GetAction() == nil {
			t.Fatalf("echoed %v", f)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("nothing came back through the relay")
	}
	if s.Streams() != 1 {
		t.Fatalf("streams %d", s.Streams())
	}
}

func TestTrustedRelayRefusals(t *testing.T) {
	t.Parallel()
	hub, s, p := trustedSetup(t)

	// A node that refuses to be vouched for is carried blind.
	blind := &Path{Configured: p.Configured, Claimed: nodeID, BlindOnly: true}
	blind.init()
	c, _, trust, err := blind.lanOpen(t.Context(), s.Addr().String(), &relayv1.LanOpen{BlindOnly: true})
	if err != nil || trust != agentv1.RelayTrust_RELAY_TRUST_BLIND {
		t.Fatalf("blind-only node: %v %v", trust, err)
	}
	_ = c.Close()

	// A frame whose origin isn't the node's certificate ends the tunnel.
	node := hub.creds(nodeID, agentv1.AgentMode_AGENT_MODE_NODE)
	ws, err := tunnel.DialHub(t.Context(), tunnel.DialConfig{
		URL: "wss://hub.invalid:8443/v1/tunnel", Subprotocol: protocol.ID, DialTLS: p.DialTLS,
		Certificate: func() *tls.Certificate { return &node.Certificate },
	})
	if err != nil {
		t.Fatal(err)
	}
	forged, _ := proto.Marshal(&agentv1.Frame{
		Seq: 1, Origin: &agentv1.Identity{Fleet: "lab", Site: "bench", Node: "n2"},
		Body: &agentv1.Frame_Hello{Hello: &agentv1.Hello{Mode: agentv1.AgentMode_AGENT_MODE_NODE, ProtocolVersions: protocol.Supported()}},
	})
	if err = ws.Write(t.Context(), websocket.MessageBinary, forged); err != nil {
		t.Fatal(err)
	}
	if _, _, err = ws.Read(t.Context()); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("forged origin: %v", err)
	}

	// Only node agents of this site may be vouched for.
	for name, creds := range map[string]tunnel.Credentials{
		"a cluster agent":     hub.creds(&agentv1.Identity{Fleet: "lab", Site: "bench", Cluster: "c9"}, agentv1.AgentMode_AGENT_MODE_CLUSTER),
		"another site's node": hub.creds(&agentv1.Identity{Fleet: "lab", Site: "elsewhere", Node: "n1"}, agentv1.AgentMode_AGENT_MODE_NODE),
	} {
		other := &Path{Configured: p.Configured, Claimed: creds.Identity}
		ws, err := tunnel.DialHub(t.Context(), tunnel.DialConfig{
			URL: "wss://hub.invalid:8443/v1/tunnel", Subprotocol: protocol.ID, DialTLS: other.DialTLS,
			Certificate: func() *tls.Certificate { return &creds.Certificate },
		})
		if err == nil {
			_ = ws.CloseNow()
			t.Errorf("%s: vouched for", name)
		}
	}

	// The hub says revoked: the node is cut off, and the relay doesn't ask
	// again for a while.
	hub.mu.Lock()
	hub.revoke = true
	hub.mu.Unlock()
	frames := make(chan *agentv1.Frame, 1)
	revoked := hub.creds(&agentv1.Identity{Fleet: "lab", Site: "bench", Cluster: "c1", Node: "n3"}, agentv1.AgentMode_AGENT_MODE_NODE)
	rp := &Path{Configured: p.Configured, Claimed: revoked.Identity}
	c3 := nodeTunnel(t, hub, rp, revoked, frames)
	fp, _ := pki.Fingerprint(revoked.Certificate.Leaf.PublicKey)
	waitFor(t, "the relay remembers the refusal", func() bool { return s.refusedRecently(fp, time.Now()) })
	if c3.Connected() {
		t.Fatal("revoked node connected")
	}
	if !s.refusedRecently(fp, time.Now()) || s.refusedRecently(fp, time.Now().Add(2*refusalMemory)) {
		t.Fatal("refusal memory")
	}
}
