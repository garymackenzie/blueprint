package relay

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	relayv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/relay/v1alpha1"
)

var (
	relayID = &agentv1.Identity{Fleet: "lab", Site: "bench", Cluster: "c1"}
	nodeID  = &agentv1.Identity{Fleet: "lab", Site: "bench", Cluster: "c1", Node: "n1"}
)

// startRelay runs a relay against hub on a random LAN port.
func startRelay(t *testing.T, hub *fakeHub, tweak ...func(*Server)) *Server {
	t.Helper()
	s := &Server{URL: hub.url(), Listen: "127.0.0.1:0", MinBackoff: 20 * time.Millisecond, MaxBackoff: 50 * time.Millisecond}
	for _, fn := range tweak {
		fn(s)
	}
	s.SetCredentials(hub.creds(relayID, agentv1.AgentMode_AGENT_MODE_CLUSTER))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run: %v", err)
		}
	})
	if !s.ListenOff {
		waitFor(t, "relay listening", func() bool { return s.Addr() != nil })
	}
	return s
}

// lanOpen connects to the relay as a node agent and returns its reply.
func lanOpen(t *testing.T, s *Server, open *relayv1.LanOpen) (net.Conn, *bufio.Reader, *relayv1.LanReply) {
	t.Helper()
	var d net.Dialer
	c, err := d.DialContext(t.Context(), "tcp", s.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if err = WriteOpen(c, open); err != nil {
		t.Fatal(err)
	}
	br := bufio.NewReader(c)
	reply, err := ReadReply(br)
	if err != nil {
		t.Fatalf("reply: %v", err)
	}
	return c, br, reply
}

func TestNodeTrafficIsForwardedBlind(t *testing.T) {
	t.Parallel()
	hub := newFakeHub(t)
	s := startRelay(t, hub)
	waitFor(t, "relay tunnel", s.Ready)
	c, br, reply := lanOpen(t, s, &relayv1.LanOpen{Claimed: nodeID})
	if reply.GetStatus() != relayv1.LanReply_STATUS_READY || reply.GetTrust() != agentv1.RelayTrust_RELAY_TRUST_BLIND {
		t.Fatalf("reply = %v", reply)
	}
	payload := bytes.Repeat([]byte("ciphertext"), 10_000) // several windows
	go func() { _, _ = c.Write(payload) }()
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(br, got); err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("echo through relay: %v", err)
	}
	if s.Streams() != 1 {
		t.Fatalf("streams = %d", s.Streams())
	}
	// The relay tunnel going away ends the node's connection, so it falls back.
	hub.drop()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := br.ReadByte(); err == nil {
		t.Fatal("node connection survived the relay tunnel")
	}
	waitFor(t, "relay reconnects", func() bool { return hub.sessionCount() == 2 && s.Ready() })
}

func TestRelayReplies(t *testing.T) {
	t.Parallel()
	hub := newFakeHub(t)
	hub.refuse = true
	s := startRelay(t, hub, func(s *Server) { s.MaxStreams = 1 })

	_, _, reply := lanOpen(t, s, &relayv1.LanOpen{Probe: true})
	if reply.GetStatus() != relayv1.LanReply_STATUS_NO_UPSTREAM {
		t.Fatalf("probe without upstream = %v", reply)
	}
	if _, err := s.DialLocal(t.Context(), "tcp", "hub"); err == nil {
		t.Fatal("local dial without upstream succeeded")
	}
	hub.mu.Lock()
	hub.refuse = false
	hub.mu.Unlock()
	waitFor(t, "relay tunnel", s.Ready)

	if _, _, reply = lanOpen(t, s, &relayv1.LanOpen{Probe: true}); reply.GetStatus() != relayv1.LanReply_STATUS_READY {
		t.Fatalf("probe = %v", reply)
	}
	if _, _, reply = lanOpen(t, s, &relayv1.LanOpen{}); reply.GetStatus() != relayv1.LanReply_STATUS_READY {
		t.Fatalf("first node = %v", reply)
	}
	waitFor(t, "stream open", func() bool { return s.Streams() == 1 })
	if _, _, reply = lanOpen(t, s, &relayv1.LanOpen{}); reply.GetStatus() != relayv1.LanReply_STATUS_BUSY {
		t.Fatalf("second node = %v, want busy", reply)
	}
}

func TestRelayRejectsGarbage(t *testing.T) {
	t.Parallel()
	hub := newFakeHub(t)
	s := startRelay(t, hub)
	var d net.Dialer
	c, err := d.DialContext(t.Context(), "tcp", s.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if _, err = c.Write([]byte("GET / HTTP/1.1\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if n, err := c.Read(make([]byte, 16)); err == nil {
		t.Fatalf("relay answered %d bytes to garbage", n)
	}
}

func TestLocalAgentAndRenewal(t *testing.T) {
	t.Parallel()
	hub := newFakeHub(t)
	s := startRelay(t, hub, func(s *Server) { s.ListenOff = true })
	waitFor(t, "relay tunnel", s.Ready)
	c, err := s.DialLocal(t.Context(), "tcp", "hub:8443")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = c.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 5)
	if _, err = io.ReadFull(c, got); err != nil || string(got) != "hello" {
		t.Fatalf("local stream echo %q, %v", got, err)
	}
	s.SetCredentials(hub.creds(relayID, agentv1.AgentMode_AGENT_MODE_CLUSTER))
	waitFor(t, "reconnect with the new certificate", func() bool { return hub.sessionCount() == 2 })
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if hub.serials[0] == hub.serials[1] {
		t.Fatal("relay reconnected with the old certificate")
	}
}

func TestPreambleRoundTrip(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	if err := WriteOpen(&buf, &relayv1.LanOpen{Claimed: nodeID, BlindOnly: true}); err != nil {
		t.Fatal(err)
	}
	got, err := ReadOpen(bufio.NewReader(&buf))
	if err != nil || !got.GetBlindOnly() || got.GetClaimed().GetNode() != "n1" {
		t.Fatalf("round trip: %v %v", got, err)
	}
	for name, raw := range map[string][]byte{
		"wrong magic": []byte("BPRL9\n\x00"),
		"too long":    append([]byte(Magic), 0xff, 0xff, 0x03),
		"truncated":   append([]byte(Magic), 0x05, 0x01),
		"not proto":   append([]byte(Magic), 0x02, 0xff, 0xff),
	} {
		if _, err := ReadOpen(bufio.NewReader(bytes.NewReader(raw))); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
