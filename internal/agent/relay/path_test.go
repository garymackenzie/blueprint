package relay

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	relayv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/relay/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/tunnel"
)

// lanRelay is a fake relay on the LAN: it answers preambles with status
// and trust, then writes "relay" to the node.
type lanRelay struct {
	ln     net.Listener
	mu     sync.Mutex
	status relayv1.LanReply_Status
	trust  agentv1.RelayTrust
	opens  int
	probes int
	last   relayv1.StreamPurpose
}

func (r *lanRelay) lastPurpose() relayv1.StreamPurpose {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.last
}

func newLANRelay(t *testing.T) *lanRelay {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r := &lanRelay{ln: ln, status: relayv1.LanReply_STATUS_READY, trust: agentv1.RelayTrust_RELAY_TRUST_BLIND}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go r.serve(c)
		}
	}()
	return r
}

func (r *lanRelay) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	open, err := ReadOpen(bufio.NewReader(c))
	if err != nil {
		return
	}
	r.mu.Lock()
	if open.GetProbe() {
		r.probes++
	} else {
		r.opens++
		r.last = open.GetPurpose()
	}
	st, tr := r.status, r.trust
	r.mu.Unlock()
	if WriteReply(c, &relayv1.LanReply{Status: st, Trust: tr}) != nil || st != relayv1.LanReply_STATUS_READY || open.GetProbe() {
		return
	}
	_, _ = c.Write([]byte("relay"))
	_, _ = io.Copy(io.Discard, c)
}

func (r *lanRelay) set(st relayv1.LanReply_Status) { r.mu.Lock(); r.status = st; r.mu.Unlock() }

// counts returns the opens and probes the relay has answered.
func (r *lanRelay) counts() (opens, probes int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.opens, r.probes
}
func (r *lanRelay) addr() string { return r.ln.Addr().String() }

// directHub is a stand-in for the hub's address: it writes "direct".
func directHub(t *testing.T) string {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = c.Write([]byte("direct"))
			_ = c.Close()
		}
	}()
	return ln.Addr().String()
}

// testPath returns a Path with a fake clock and sleeps that are recorded,
// not slept.
type pathHarness struct {
	p         *Path
	mu        sync.Mutex
	now       time.Time
	sleeps    []time.Duration // the maximum jitter asked for, per sleep
	reconnect atomic.Int32
}

func newPath(configured ...string) *pathHarness {
	h := &pathHarness{now: time.Unix(1_000_000, 0)}
	h.p = &Path{
		Configured: configured, Claimed: nodeID,
		Now:   func() time.Time { h.mu.Lock(); defer h.mu.Unlock(); return h.now },
		Sleep: func(ctx context.Context, _ time.Duration) error { return ctx.Err() },
		Jitter: func(max time.Duration) time.Duration {
			h.mu.Lock()
			h.sleeps = append(h.sleeps, max)
			h.mu.Unlock()
			return max
		},
		Reconnect: func() { h.reconnect.Add(1) },
	}
	return h
}

func (h *pathHarness) advance(d time.Duration) { h.mu.Lock(); h.now = h.now.Add(d); h.mu.Unlock() }

func (h *pathHarness) jitters() []time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]time.Duration(nil), h.sleeps...)
}

// greeting dials through the path and returns the first bytes received.
func greeting(t *testing.T, p *Path, hub string) string {
	t.Helper()
	c, err := p.DialContext(t.Context(), "tcp", hub)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 6)
	n, _ := io.ReadAtLeast(c, buf, 5)
	return string(buf[:n])
}

func TestPathPrefersAReadyRelay(t *testing.T) {
	t.Parallel()
	r, hub := newLANRelay(t), directHub(t)
	h := newPath(r.addr())
	if got := greeting(t, h.p, hub); got != "relay" {
		t.Fatalf("went %q, want through the relay", got)
	}
	if h.p.Via() != r.addr() {
		t.Fatalf("via = %q", h.p.Via())
	}
}

func TestPathFallsBackAfterTwoTriesWithJitter(t *testing.T) {
	t.Parallel()
	for _, st := range []relayv1.LanReply_Status{relayv1.LanReply_STATUS_BUSY, relayv1.LanReply_STATUS_NO_UPSTREAM} {
		r, hub := newLANRelay(t), directHub(t)
		r.set(st)
		h := newPath(r.addr())
		if got := greeting(t, h.p, hub); got != "direct" {
			t.Fatalf("%s: went %q, want direct", st, got)
		}
		if j := h.jitters(); len(j) != 2 || j[0] != retryJitter || j[1] != fallbackJitter {
			t.Fatalf("%s: jitters %v, want one retry (5s) then the fallback spread (30s)", st, j)
		}
		if opens, _ := r.counts(); opens != 2 || h.p.Via() != RouteDirect {
			t.Fatalf("%s: %d opens, via %q", st, opens, h.p.Via())
		}
		// Once down, the relay isn't tried again until it answers probes.
		_ = greeting(t, h.p, hub)
		if opens, _ := r.counts(); opens != 2 {
			t.Fatalf("%s: relay tried while down (%d opens)", st, opens)
		}
	}
}

func TestPathIgnoresATrustedOnlyOrDeadRelay(t *testing.T) {
	t.Parallel()
	r, hub := newLANRelay(t), directHub(t)
	r.trust = agentv1.RelayTrust_RELAY_TRUST_TRUSTED
	blindOnly := newPath(r.addr())
	blindOnly.p.BlindOnly = true // BP_RELAY_TRUST=never
	if got := greeting(t, blindOnly.p, hub); got != "direct" {
		t.Fatalf("trusted relay with BP_RELAY_TRUST=never: went %q", got)
	}
	// A relay host that hangs up at once. The port stays bound for the whole
	// test: a closed listener's port could be handed to another parallel
	// test's fake relay, which would then count this test's attempts.
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	dead := ln.Addr().String()
	if got := greeting(t, newPath(dead).p, hub); got != "direct" {
		t.Fatalf("dead relay: went %q", got)
	}
}

func TestPathReport(t *testing.T) {
	t.Parallel()
	transport := errors.New("connection reset")
	tests := []struct {
		name     string
		results  []tunnel.SessionResult
		wantDown bool
		wantFail int
	}{
		{"hub closed: no penalty", []tunnel.SessionResult{{Established: true, HubClosed: true}, {Established: true, HubClosed: true}}, false, 0},
		{"relay dropped a working session: retry once", []tunnel.SessionResult{{Established: true, Err: transport}}, false, 1},
		{"handshake failed through the relay twice", []tunnel.SessionResult{{Err: transport}, {Err: transport}}, true, 2},
		{"a working session after a failure resets", []tunnel.SessionResult{{Err: transport}, {Established: true, HubClosed: true}}, false, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newPath("10.0.0.1:8444")
			h.p.init()
			h.p.setVia("10.0.0.1:8444")
			for _, r := range tc.results {
				h.p.Report(r)
			}
			h.p.mu.Lock()
			defer h.p.mu.Unlock()
			if h.p.down != tc.wantDown || h.p.fails != tc.wantFail {
				t.Fatalf("down=%v fails=%d, want %v %d", h.p.down, h.p.fails, tc.wantDown, tc.wantFail)
			}
		})
	}
	// Direct sessions never count against the relay.
	h := newPath("10.0.0.1:8444")
	h.p.setVia(RouteDirect)
	h.p.Report(tunnel.SessionResult{Err: transport})
	h.p.Report(tunnel.SessionResult{Err: transport})
	if h.p.down {
		t.Fatal("direct failures took the relay down")
	}
}

func TestPathReturnsAfterTwoProbesAndTwoMinutes(t *testing.T) {
	t.Parallel()
	r, hub := newLANRelay(t), directHub(t)
	r.set(relayv1.LanReply_STATUS_NO_UPSTREAM)
	h := newPath(r.addr())
	_ = greeting(t, h.p, hub) // falls back
	r.set(relayv1.LanReply_STATUS_READY)

	h.advance(time.Minute)
	h.p.probeOnce(t.Context())
	if _, probes := r.counts(); probes != 0 {
		t.Fatal("probed before the two-minute minimum")
	}
	h.advance(time.Minute + time.Second)
	h.p.probeOnce(t.Context())
	if _, probes := r.counts(); probes != 1 || h.reconnect.Load() != 0 {
		t.Fatalf("after one ready probe: %d probes, %d reconnects", probes, h.reconnect.Load())
	}
	r.set(relayv1.LanReply_STATUS_BUSY) // a miss resets the count
	h.p.probeOnce(t.Context())
	r.set(relayv1.LanReply_STATUS_READY)
	h.p.probeOnce(t.Context())
	if h.reconnect.Load() != 0 {
		t.Fatal("returned without two ready probes in a row")
	}
	h.p.probeOnce(t.Context())
	if h.reconnect.Load() != 1 {
		t.Fatal("did not return after two ready probes")
	}
	if got := greeting(t, h.p, hub); got != "relay" {
		t.Fatalf("after returning went %q", got)
	}
}

func TestPathSiteRelay(t *testing.T) {
	t.Parallel()
	r, hub := newLANRelay(t), directHub(t)
	h := newPath() // nothing configured: direct until the hub names a relay
	if got := greeting(t, h.p, hub); got != "direct" {
		t.Fatalf("went %q", got)
	}
	relayIdentity := &agentv1.Identity{Fleet: "lab", Site: "bench", Cluster: "c1"}
	h.p.SetSiteRelay(&agentv1.SiteRelay{Epoch: 2, Relay: relayIdentity, Addresses: []string{r.addr()}})
	if h.reconnect.Load() != 1 {
		t.Fatal("a direct agent did not move to the named relay")
	}
	if got := greeting(t, h.p, hub); got != "relay" {
		t.Fatalf("went %q, want the advertised relay", got)
	}
	h.p.SetSiteRelay(&agentv1.SiteRelay{Epoch: 1, Relay: relayIdentity}) // stale
	h.p.SetSiteRelay(&agentv1.SiteRelay{Epoch: 2, Relay: relayIdentity}) // repeated
	if h.reconnect.Load() != 1 || greeting(t, h.p, hub) != "relay" {
		t.Fatal("a stale or repeated SiteRelay changed the path")
	}
	// The site's relay moves elsewhere: leave the old one.
	h.p.SetSiteRelay(&agentv1.SiteRelay{Epoch: 3, Relay: relayIdentity, Addresses: []string{"10.9.9.9:8444"}})
	if h.reconnect.Load() != 2 {
		t.Fatal("agent stayed on a relay no longer named")
	}
	// This agent is the relay: no LAN relay for itself.
	h.p.SetSiteRelay(&agentv1.SiteRelay{Epoch: 4, Relay: nodeID, YouAreRelay: true, Addresses: []string{r.addr()}})
	if got := greeting(t, h.p, hub); got != "direct" {
		t.Fatalf("relay agent went %q", got)
	}
}

func TestPathLocalRelay(t *testing.T) {
	t.Parallel()
	hub := directHub(t)
	h := newPath()
	ready := atomic.Bool{}
	h.p.SetLocal(func(context.Context, string, string) (net.Conn, error) {
		a, b := net.Pipe()
		go func() { _, _ = b.Write([]byte("local")); _ = b.Close() }()
		return a, nil
	}, ready.Load)
	if got := greeting(t, h.p, hub); got != "direct" {
		t.Fatalf("relay not ready: went %q", got)
	}
	ready.Store(true)
	h.p.probeOnce(t.Context())
	h.p.probeOnce(t.Context())
	if h.reconnect.Load() != 1 {
		t.Fatal("did not move to the local relay once ready")
	}
	if got := greeting(t, h.p, hub); got != "local" || h.p.Via() != RouteLocal {
		t.Fatalf("went %q via %q", got, h.p.Via())
	}
}

func TestPathDirectMode(t *testing.T) {
	t.Parallel()
	r, hub := newLANRelay(t), directHub(t)
	h := newPath(r.addr())
	h.p.Direct = true
	if got, opens := greeting(t, h.p, hub), fst(r.counts()); got != "direct" || opens != 0 {
		t.Fatalf("direct mode went %q (%d relay opens)", got, opens)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := h.p.Run(ctx); err != nil {
		t.Fatal(err)
	}
}

func fst(a, _ int) int { return a }
