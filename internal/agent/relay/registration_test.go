package relay

import (
	"errors"
	"io"
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	relayv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/relay/v1alpha1"
)

func registrationLAN() *relayv1.LanOpen {
	return &relayv1.LanOpen{Purpose: relayv1.StreamPurpose_STREAM_PURPOSE_REGISTRATION}
}

// A registration is carried blind even when the hub trusts the relay, and
// a new agent needs no certificate or claimed identity (ADR-0022).
func TestRegistrationIsCarriedBlind(t *testing.T) {
	t.Parallel()
	hub := newFakeHub(t)
	hub.registration = true
	hub.trust = agentv1.RelayTrust_RELAY_TRUST_TRUSTED
	s := startRelay(t, hub)
	waitFor(t, "relay tunnel", s.Ready)
	c, br, reply := lanOpen(t, s, registrationLAN())
	if reply.GetStatus() != relayv1.LanReply_STATUS_READY || reply.GetTrust() != agentv1.RelayTrust_RELAY_TRUST_BLIND {
		t.Fatalf("reply = %v, want ready and blind", reply)
	}
	if _, err := c.Write([]byte("ClientHello")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len("ClientHello"))
	if _, err := io.ReadFull(br, got); err != nil || string(got) != "ClientHello" {
		t.Fatalf("echo through relay: %q %v", got, err)
	}
	opens := hub.openList()
	if len(opens) != 1 || opens[0].GetPurpose() != relayv1.StreamPurpose_STREAM_PURPOSE_REGISTRATION || opens[0].GetVouch() != nil {
		t.Fatalf("hub saw %v, want one unvouched registration stream", opens)
	}
}

func TestRegistrationReplies(t *testing.T) {
	t.Parallel()
	hub := newFakeHub(t)
	s := startRelay(t, hub, func(s *Server) { s.MaxRegistration = 1 })
	waitFor(t, "relay tunnel", s.Ready)

	// The hub doesn't take registrations: refused at once, probe included.
	for _, open := range []*relayv1.LanOpen{registrationLAN(), {Purpose: relayv1.StreamPurpose_STREAM_PURPOSE_REGISTRATION, Probe: true}} {
		if _, _, reply := lanOpen(t, s, open); reply.GetStatus() != relayv1.LanReply_STATUS_REFUSED {
			t.Fatalf("%v without hub support: %v", open, reply)
		}
	}
	if _, err := s.DialRegistration(t.Context(), "tcp", "hub"); !errors.Is(err, ErrRegistrationOff) {
		t.Fatalf("local registration without hub support: %v", err)
	}
	if _, _, reply := lanOpen(t, s, &relayv1.LanOpen{Purpose: relayv1.StreamPurpose(9)}); reply.GetStatus() != relayv1.LanReply_STATUS_REFUSED {
		t.Fatalf("unknown purpose: %v", reply)
	}

	hub.mu.Lock()
	hub.registration = true
	hub.mu.Unlock()
	hub.drop() // reconnect to learn the hub's new answer
	waitFor(t, "relay tunnel with registration", func() bool { return hub.sessionCount() == 2 && s.Ready() })

	// One at a time (MaxRegistration = 1).
	first, _, reply := lanOpen(t, s, registrationLAN())
	if reply.GetStatus() != relayv1.LanReply_STATUS_READY {
		t.Fatalf("first registration: %v", reply)
	}
	if _, _, reply = lanOpen(t, s, registrationLAN()); reply.GetStatus() != relayv1.LanReply_STATUS_BUSY {
		t.Fatalf("second registration at once: %v", reply)
	}
	_ = first.Close()

	// The relay's own agent renews through its own relay tunnel.
	local, err := s.DialRegistration(t.Context(), "tcp", "hub")
	if err != nil {
		t.Fatal(err)
	}
	_ = local.Close()
}

func TestRegistrationLimits(t *testing.T) {
	t.Parallel()
	var l regLimits
	now := time.Now()
	var releases []func()
	for i := range registrationBurst {
		release, why := l.admit("10.0.0.5", 10, now)
		if release == nil {
			t.Fatalf("registration %d within the burst refused: %s", i, why)
		}
		releases = append(releases, release)
	}
	if release, _ := l.admit("10.0.0.5", 10, now); release != nil {
		t.Fatal("registration past the burst admitted")
	}
	if release, _ := l.admit("10.0.0.6", 10, now); release == nil {
		t.Fatal("another address was limited too")
	}
	if release, _ := l.admit("10.0.0.5", 10, now.Add(11*time.Second)); release == nil {
		t.Fatal("not refilled after 10s (6 a minute)")
	}
	// Releasing twice frees one place only.
	releases[0]()
	releases[0]()
	if l.open != registrationBurst+1 {
		t.Fatalf("open = %d after one release, want %d", l.open, registrationBurst+1)
	}
	if release, why := l.admit("10.0.0.7", registrationBurst+1, now); release != nil {
		t.Fatalf("admitted over the open limit (%s)", why)
	}
}
