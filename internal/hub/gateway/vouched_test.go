package gateway

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	relayv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/relay/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/pki"
	"github.com/garymackenzie/blueprint/internal/protocol"
	"github.com/garymackenzie/blueprint/internal/protocol/relaymux"
)

// newCluster issues a cluster agent certificate (a trusted relay can only
// be a cluster agent).
func (h *harness) newCluster(site, cluster string) agent {
	h.t.Helper()
	id := &agentv1.Identity{Fleet: "lab", Site: site, Cluster: cluster}
	key, err := pki.NewKey()
	if err != nil {
		h.t.Fatal(err)
	}
	der, err := pki.NewCSR(key, id)
	if err != nil {
		h.t.Fatal(err)
	}
	csr, _, _, err := pki.ParseCSR(der)
	if err != nil {
		h.t.Fatal(err)
	}
	leaf, err := h.ca.IssueAgent(csr, time.Hour, time.Now())
	if err != nil {
		h.t.Fatal(err)
	}
	fp, _ := pki.Fingerprint(key.Public())
	h.dir.set(id, fp, false)
	return agent{id: id, key: key, chain: h.ca.ChainFor(leaf)}
}

// vouchedAgent is a node agent's tunnel as a trusted relay carries it.
type vouchedAgent struct {
	s   *relaymux.Stream
	id  *agentv1.Identity
	seq uint64
}

func (v *vouchedAgent) send(t *testing.T, f *agentv1.Frame) {
	t.Helper()
	v.seq++
	f.Seq = v.seq
	if f.Origin == nil {
		f.Origin = v.id
	}
	data, err := proto.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	if err = relaymux.WriteFrame(v.s, data); err != nil {
		t.Fatalf("writing a vouched frame: %v", err)
	}
}

func (v *vouchedAgent) recv() (*agentv1.Frame, error) {
	data, err := relaymux.ReadFrame(v.s, DefaultMaxFrame)
	if err != nil {
		return nil, err
	}
	f := &agentv1.Frame{}
	return f, proto.Unmarshal(data, f)
}

// vouch opens a vouched stream for a and, if hello, completes the handshake.
func (r *testRelay) vouch(ctx context.Context, t *testing.T, a agent, fp string, hello bool) *vouchedAgent {
	t.Helper()
	s, err := r.mux.Open(ctx, &relayv1.Open{LanRemote: "10.0.0.8:41000", Vouch: &relayv1.Vouch{Identity: a.id, Mode: nodeMode, KeyFingerprint: fp}})
	if err != nil {
		t.Fatal(err)
	}
	v := &vouchedAgent{s: s, id: a.id}
	if hello {
		v.send(t, &agentv1.Frame{Body: &agentv1.Frame_Hello{Hello: &agentv1.Hello{Mode: nodeMode, AgentVersion: "test", ProtocolVersions: protocol.Supported()}}})
		ack, err := v.recv()
		if err != nil || ack.GetHelloAck() == nil {
			t.Fatalf("vouched hello: %v %v (close %v)", ack, err, s.PeerClose())
		}
	}
	return v
}

func closedWith(t *testing.T, s *relaymux.Stream, want relayv1.Close_Code) {
	t.Helper()
	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Fatalf("stream not closed (want %v)", want)
	}
	if got := s.PeerClose().GetCode(); got != want {
		t.Fatalf("closed with %v (%s), want %v", got, s.PeerClose().GetReason(), want)
	}
}

func TestVouchedAgents(t *testing.T) {
	t.Parallel()
	var trusted atomic.Bool
	trusted.Store(true)
	h := newHarness(t, time.Second, func(c *Config) {
		c.RelayTrust = func(context.Context, Conn) agentv1.RelayTrust {
			if trusted.Load() {
				return agentv1.RelayTrust_RELAY_TRUST_TRUSTED
			}
			return agentv1.RelayTrust_RELAY_TRUST_BLIND
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	relayAgent := h.newCluster("bench", "edge")
	r, _, err := h.openRelay(ctx, relayAgent)
	if err != nil {
		t.Fatal(err)
	}
	if r.ack.GetTrust() != agentv1.RelayTrust_RELAY_TRUST_TRUSTED {
		t.Fatalf("cluster relay granted %v", r.ack.GetTrust())
	}
	n1, n2 := h.newAgent(h.ca, "n1", true), h.newAgent(h.ca, "n2", true)
	fp1, _ := pki.Fingerprint(n1.key.Public())
	fp2, _ := pki.Fingerprint(n2.key.Public())

	// A vouched agent is a tunnel like any other: frames both ways, its
	// connection marked vouched and via the relay.
	v1 := r.vouch(ctx, t, n1, fp1, true)
	waitFor(t, func() bool { _, ok := h.conn(n1.id); return ok })
	info, _ := h.conn(n1.id)
	if !info.Vouched || !sameIdentity(info.Via, relayAgent.id) {
		t.Fatalf("conn %+v", info)
	}
	waitFor(t, func() bool { return r.authenticated(v1.s.ID()) == identityKey(n1.id) })
	v1.send(t, &agentv1.Frame{Body: &agentv1.Frame_Heartbeat{Heartbeat: &agentv1.Heartbeat{}}})
	if f := <-h.frames; f.GetHeartbeat() == nil {
		t.Fatalf("frame %v", f)
	}
	// Hub-to-agent frames, an action envelope included, reach the agent
	// unchanged: the target verifies them, not the relay (invariant 4).
	if err = h.gw.Send(ctx, n1.id, &agentv1.Frame{Body: &agentv1.Frame_Action{Action: &agentv1.ActionEnvelope{}}}); err != nil {
		t.Fatal(err)
	}
	if f, err := v1.recv(); err != nil || f.GetAction() == nil {
		t.Fatalf("envelope through the relay: %v %v", f, err)
	}

	// The hub's checks on every vouch.
	other := h.newAgentAt(h.ca, "elsewhere", "x", true)
	fpOther, _ := pki.Fingerprint(other.key.Public())
	unknown := h.newAgent(h.ca, "ghost", false)
	for name, tc := range map[string]struct {
		a    agent
		fp   string
		want relayv1.Close_Code
	}{
		"another site":        {other, fpOther, relayv1.Close_CODE_REFUSED},
		"not the current key": {n2, fp1, relayv1.Close_CODE_REVOKED},
		"unknown agent":       {unknown, fp1, relayv1.Close_CODE_REVOKED},
	} {
		t.Run(name, func(t *testing.T) {
			closedWith(t, r.vouch(ctx, t, tc.a, tc.fp, false).s, tc.want)
		})
	}
	// A frame from another identity on a vouched stream ends it.
	v2 := r.vouch(ctx, t, n2, fp2, true)
	v2.send(t, &agentv1.Frame{Origin: n1.id, Body: &agentv1.Frame_Heartbeat{Heartbeat: &agentv1.Heartbeat{}}})
	closedWith(t, v2.s, relayv1.Close_CODE_REFUSED)

	// Revocation reaches a vouched agent behind a healthy relay.
	h.dir.set(n1.id, fp1, true)
	h.gw.Revalidate(ctx)
	closedWith(t, v1.s, relayv1.Close_CODE_REVOKED)
	if h.gw.RelayTunnels() != 1 {
		t.Fatal("revoking a node closed the relay")
	}

	// Leaving trusted mode tells the relay and closes what it vouched for.
	v2 = r.vouch(ctx, t, n2, fp2, true)
	waitFor(t, func() bool { _, ok := h.conn(n2.id); return ok })
	h.gw.SetRelayTrust(ctx, relayAgent.id, agentv1.RelayTrust_RELAY_TRUST_BLIND)
	closedWith(t, v2.s, relayv1.Close_CODE_TRUST_CHANGED)
	waitFor(t, func() bool { r.mu.Lock(); defer r.mu.Unlock(); return r.trust == agentv1.RelayTrust_RELAY_TRUST_BLIND })
	closedWith(t, r.vouch(ctx, t, n2, fp2, false).s, relayv1.Close_CODE_TRUST_CHANGED)
	// A node agent can't be made a trusted relay.
	h.gw.SetRelayTrust(ctx, n2.id, agentv1.RelayTrust_RELAY_TRUST_TRUSTED)
}

func TestVouchedConnCloseCodes(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var sent []*relayv1.Close
	m := relaymux.New(t.Context(), relaymux.Config{Send: func(_ context.Context, f *relayv1.RelayFrame) error {
		mu.Lock()
		defer mu.Unlock()
		if c := f.GetClose(); c != nil {
			sent = append(sent, c)
		}
		return nil
	}})
	for i, reason := range []string{errInvalidated.Error(), errTrustChanged.Error(), "protocol violation", "closed"} {
		if err := m.Deliver(&relayv1.RelayFrame{Body: &relayv1.RelayFrame_Open{Open: &relayv1.Open{StreamId: uint32(i + 1)}}}); err != nil {
			t.Fatal(err)
		}
		s, _ := m.Accept(t.Context())
		code := websocket.StatusPolicyViolation
		if i == 3 {
			code = websocket.StatusNormalClosure
		}
		_ = (&vouchedConn{s: s}).Close(code, reason)
	}
	want := []relayv1.Close_Code{relayv1.Close_CODE_REVOKED, relayv1.Close_CODE_TRUST_CHANGED, relayv1.Close_CODE_REFUSED, relayv1.Close_CODE_NORMAL}
	mu.Lock()
	defer mu.Unlock()
	for i, c := range sent {
		if c.GetCode() != want[i] {
			t.Errorf("close %d: %v, want %v", i, c.GetCode(), want[i])
		}
	}
}
