package tools

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/protocol/mcptunnel"
)

// hub is a fake hub: MCP clients whose streams reach the agent's Server
// through HandleFrame, as over the tunnel.
type hub struct {
	t   *testing.T
	srv *Server

	mu    sync.Mutex
	conns map[string]*mcptunnel.Conn
	ends  []string // streams the agent ended
}

func newHub(t *testing.T, cfg Config) *hub {
	t.Helper()
	h := &hub{t: t, conns: map[string]*mcptunnel.Conn{}}
	cfg.Send = h.fromAgent
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	h.srv = srv
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); _ = srv.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	// Run sets the server's context; wait until sessions can start.
	waitFor(t, "Run to start", func() bool {
		srv.mu.Lock()
		defer srv.mu.Unlock()
		return srv.ctx != nil
	})
	return h
}

func (h *hub) fromAgent(_ context.Context, m *agentv1.McpMessage) error {
	h.mu.Lock()
	c := h.conns[m.GetStreamId()]
	if m.GetEnd() {
		h.ends = append(h.ends, m.GetStreamId())
	}
	h.mu.Unlock()
	if c == nil {
		return nil
	}
	return c.Deliver(m)
}

// waitFor polls cond for up to 5 seconds.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// lastUsed is when the agent's end of stream id was last used (zero if the
// agent no longer has it), for failure messages.
func (h *hub) lastUsed(id string) time.Time {
	h.srv.mu.Lock()
	defer h.srv.mu.Unlock()
	if sess := h.srv.sessions[id]; sess != nil {
		return sess.conn.LastUsed()
	}
	return time.Time{}
}

func (h *hub) endsSent() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.ends...)
}

// connect opens a session, returning the client session and its stream.
func (h *hub) connect() (*mcp.ClientSession, *mcptunnel.Conn) {
	h.t.Helper()
	id := mcptunnel.NewStreamID()
	conn, err := mcptunnel.New(h.t.Context(), id, func(ctx context.Context, m *agentv1.McpMessage) error {
		h.srv.HandleFrame(ctx, &agentv1.Frame{Body: &agentv1.Frame_Mcp{Mcp: m}})
		return nil
	}, mcptunnel.Options{})
	if err != nil {
		h.t.Fatal(err)
	}
	h.mu.Lock()
	h.conns[id] = conn
	h.mu.Unlock()
	cli := mcp.NewClient(&mcp.Implementation{Name: "hub", Version: "test"}, nil)
	cs, err := cli.Connect(h.t.Context(), conn, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = cs.Close() })
	return cs, conn
}

func toolNames(t *testing.T, cs *mcp.ClientSession) []string {
	t.Helper()
	res, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	return names
}

type noArgs struct{}

// testTool returns a tool that answers "ok:<name>".
func testTool(name string, class Class) Tool {
	return Tool{Name: name, Class: class, Add: func(s *mcp.Server) {
		mcp.AddTool(s, &mcp.Tool{Name: name}, func(context.Context, *mcp.CallToolRequest, noArgs) (*mcp.CallToolResult, map[string]string, error) {
			return nil, map[string]string{"ok": name}, nil
		})
	}}
}

func testTools() []Tool {
	return []Tool{testTool("read_a", ReadOnly), testTool("read_b", ReadOnly), testTool("write_c", ReadWrite)}
}

func TestPolicy(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		neverWrite  bool
		policy      *agentv1.ToolPolicy
		want        []string
		wantLocked  bool
		olderPolicy *agentv1.ToolPolicy // applied after policy; must be ignored
	}{
		{name: "default: read-only tools", want: []string{"read_a", "read_b"}},
		{
			name:   "hub disables a tool",
			policy: &agentv1.ToolPolicy{Version: 2, DisabledTools: []string{"read_b"}},
			want:   []string{"read_a"},
		},
		{
			name:   "hub allows read-write",
			policy: &agentv1.ToolPolicy{Version: 2, AllowReadWrite: true},
			want:   []string{"read_a", "read_b", "write_c"},
		},
		{
			name:       "site forbids read-write whatever the hub says",
			neverWrite: true,
			policy:     &agentv1.ToolPolicy{Version: 2, AllowReadWrite: true},
			want:       []string{"read_a", "read_b"},
			wantLocked: true,
		},
		{
			name:        "an older policy is ignored",
			policy:      &agentv1.ToolPolicy{Version: 5, DisabledTools: []string{"read_a"}},
			olderPolicy: &agentv1.ToolPolicy{Version: 4},
			want:        []string{"read_b"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newHub(t, Config{Tools: testTools(), NeverAllowWrite: tc.neverWrite})
			for _, p := range []*agentv1.ToolPolicy{tc.policy, tc.olderPolicy} {
				if p != nil && !h.srv.HandleFrame(t.Context(), &agentv1.Frame{Body: &agentv1.Frame_ToolPolicy{ToolPolicy: p}}) {
					t.Fatal("policy frame not handled")
				}
			}
			cs, _ := h.connect()
			if diff := cmp.Diff(tc.want, toolNames(t, cs)); diff != "" {
				t.Errorf("listed tools (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.want, h.srv.Exposed()); diff != "" {
				t.Errorf("Exposed (-want +got):\n%s", diff)
			}
			wantCaps := []string{CapabilityMCP}
			if tc.wantLocked {
				wantCaps = append(wantCaps, CapabilityWriteLocked)
			}
			if diff := cmp.Diff(wantCaps, h.srv.Capabilities()); diff != "" {
				t.Errorf("Capabilities (-want +got):\n%s", diff)
			}
		})
	}
}

func TestPolicyChangeReachesOpenSessions(t *testing.T) {
	t.Parallel()
	h := newHub(t, Config{Tools: testTools()})
	cs, _ := h.connect()
	if _, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "read_b"}); err != nil {
		t.Fatal(err)
	}
	h.srv.ApplyPolicy(t.Context(), &agentv1.ToolPolicy{Version: 1, DisabledTools: []string{"read_b"}})
	if diff := cmp.Diff([]string{"read_a"}, toolNames(t, cs)); diff != "" {
		t.Errorf("tools after the change (-want +got):\n%s", diff)
	}
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "read_b"})
	if err == nil && !res.IsError {
		t.Fatal("a disabled tool could still be called")
	}
	// Re-enabling exposes it again.
	h.srv.ApplyPolicy(t.Context(), &agentv1.ToolPolicy{Version: 2})
	if res, err = cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "read_b"}); err != nil || res.IsError {
		t.Fatalf("re-enabled tool: %v %+v", err, res)
	}
}

func TestSessionLimitClosesLeastRecent(t *testing.T) {
	t.Parallel()
	now := time.Unix(1000, 0)
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func() { mu.Lock(); now = now.Add(time.Second); mu.Unlock() }
	h := newHub(t, Config{Tools: testTools(), MaxSessions: 2, Now: clock})
	_, first := h.connect()
	advance()
	cs2, _ := h.connect()
	advance()
	if _, err := cs2.CallTool(t.Context(), &mcp.CallToolParams{Name: "read_a"}); err != nil {
		t.Fatal(err)
	}
	advance()
	cs3, _ := h.connect()
	select {
	case <-first.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("least recently used session not closed")
	}
	if got := h.srv.Sessions(); got != 2 {
		t.Fatalf("sessions = %d, want 2", got)
	}
	for _, cs := range []*mcp.ClientSession{cs2, cs3} {
		if _, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "read_a"}); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, "the eviction's end", func() bool { return len(h.endsSent()) == 1 })
	if ends := h.endsSent(); len(ends) != 1 || ends[0] != first.SessionID() {
		t.Fatalf("ends sent %v, want only %s", ends, first.SessionID())
	}
}

func TestIdleSessionsClose(t *testing.T) {
	t.Parallel()
	now := time.Unix(1000, 0)
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	h := newHub(t, Config{Tools: testTools(), IdleTimeout: time.Minute, Now: clock})
	_, idle := h.connect()
	mu.Lock()
	now = now.Add(2 * time.Minute)
	mu.Unlock()
	busy, _ := h.connect()
	h.srv.closeIdle()
	// closeIdle ends the stream before it returns; the bound is only so a
	// regression fails in seconds rather than at the 10-minute test timeout.
	select {
	case <-idle.Done():
	case <-time.After(5 * time.Second):
		t.Fatalf("idle session not closed: last used %v, cutoff %v", h.lastUsed(idle.SessionID()), clock().Add(-time.Minute))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := busy.CallTool(ctx, &mcp.CallToolParams{Name: "read_a"}); err != nil {
		t.Fatal(err)
	}
	if got := h.srv.Sessions(); got != 1 {
		t.Fatalf("sessions = %d, want 1", got)
	}
}

func TestUnknownStreamIsRefused(t *testing.T) {
	t.Parallel()
	h := newHub(t, Config{Tools: testTools()})
	id := mcptunnel.NewStreamID()
	call := []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	h.srv.HandleFrame(t.Context(), &agentv1.Frame{Body: &agentv1.Frame_Mcp{Mcp: &agentv1.McpMessage{StreamId: id, Jsonrpc: call}}})
	waitFor(t, "the refusal", func() bool { return len(h.endsSent()) == 1 })
	if diff := cmp.Diff([]string{id}, h.endsSent()); diff != "" {
		t.Fatalf("ends (-want +got):\n%s", diff)
	}
	// Invalid stream ids and ends for unknown streams are dropped silently.
	h.srv.HandleFrame(t.Context(), &agentv1.Frame{Body: &agentv1.Frame_Mcp{Mcp: &agentv1.McpMessage{StreamId: "x", Jsonrpc: call}}})
	h.srv.HandleFrame(t.Context(), &agentv1.Frame{Body: &agentv1.Frame_Mcp{Mcp: &agentv1.McpMessage{StreamId: mcptunnel.NewStreamID(), End: true}}})
	if got := len(h.endsSent()); got != 1 || h.srv.Sessions() != 0 {
		t.Fatalf("ends = %d, sessions = %d", got, h.srv.Sessions())
	}
}

func TestResetDropsSessionsQuietly(t *testing.T) {
	t.Parallel()
	h := newHub(t, Config{Tools: testTools()})
	_, a := h.connect()
	_, b := h.connect()
	h.srv.Reset()
	if h.srv.Sessions() != 0 {
		t.Fatal("sessions left after Reset")
	}
	if ends := h.endsSent(); len(ends) != 0 {
		t.Fatalf("Reset told the hub: %v", ends)
	}
	// The hub's ends don't know yet; a new message gets the stream refused.
	_ = a
	_ = b
}

func TestOtherFramesNotHandled(t *testing.T) {
	t.Parallel()
	h := newHub(t, Config{Tools: testTools()})
	if h.srv.HandleFrame(t.Context(), &agentv1.Frame{Body: &agentv1.Frame_Resync{Resync: &agentv1.ResyncRequest{}}}) {
		t.Fatal("handled a resync frame")
	}
}

func TestDuplicateTool(t *testing.T) {
	t.Parallel()
	_, err := New(Config{Tools: []Tool{testTool("x", ReadOnly), testTool("x", ReadWrite)}})
	if !errors.Is(err, ErrDuplicateTool) {
		t.Fatalf("New: %v", err)
	}
}

func TestConcurrentCallsAreBounded(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	var mu sync.Mutex
	running, peak := 0, 0
	slow := Tool{Name: "slow", Class: ReadOnly, Add: func(s *mcp.Server) {
		mcp.AddTool(s, &mcp.Tool{Name: "slow"}, func(context.Context, *mcp.CallToolRequest, noArgs) (*mcp.CallToolResult, map[string]int, error) {
			mu.Lock()
			running++
			peak = max(peak, running)
			mu.Unlock()
			<-release
			mu.Lock()
			running--
			mu.Unlock()
			return nil, map[string]int{}, nil
		})
	}}
	h := newHub(t, Config{Tools: []Tool{slow}, MaxCalls: 2})
	cs, _ := h.connect()
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if _, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "slow"}); err != nil {
				t.Error(err)
			}
		})
	}
	// Let calls pile up, then release them all.
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		r := running
		mu.Unlock()
		if r == 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // a third call, if unbounded, would start now
	close(release)
	wg.Wait()
	if peak != 2 {
		t.Fatalf("peak concurrent calls = %d, want 2", peak)
	}
}

// A session busy with a slow call is evicted without blocking the frame
// handler (the tunnel's read loop).
func TestEvictionDoesNotBlockFrames(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	slow := Tool{Name: "slow", Class: ReadOnly, Add: func(s *mcp.Server) {
		mcp.AddTool(s, &mcp.Tool{Name: "slow"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ noArgs) (*mcp.CallToolResult, map[string]int, error) {
			started <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
			}
			return nil, map[string]int{}, nil
		})
	}}
	h := newHub(t, Config{Tools: []Tool{slow}, MaxSessions: 1})
	defer close(release)
	busy, _ := h.connect()
	go func() { _, _ = busy.CallTool(context.WithoutCancel(t.Context()), &mcp.CallToolParams{Name: "slow"}) }()
	<-started
	done := make(chan struct{})
	go func() { defer close(done); h.connect() }() // evicts the busy session
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("opening a session blocked behind the evicted session's call")
	}
}

// Applying a policy while a session's stream is broken doesn't deadlock:
// the SDK's notification fails and closes the session, which takes the
// server's lock.
func TestPolicyWithBrokenSession(t *testing.T) {
	t.Parallel()
	var broken atomicBool
	h := &hub{t: t, conns: map[string]*mcptunnel.Conn{}}
	srv, err := New(Config{Tools: testTools(), Send: func(ctx context.Context, m *agentv1.McpMessage) error {
		if broken.get() {
			return errors.New("tunnel gone")
		}
		return h.fromAgent(ctx, m)
	}})
	if err != nil {
		t.Fatal(err)
	}
	h.srv = srv
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { _ = srv.Run(ctx) }()
	waitFor(t, "Run", func() bool { srv.mu.Lock(); defer srv.mu.Unlock(); return srv.ctx != nil })
	h.connect()
	broken.set(true)
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.ApplyPolicy(t.Context(), &agentv1.ToolPolicy{Version: 1, DisabledTools: []string{"read_a"}})
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("ApplyPolicy deadlocked")
	}
	if diff := cmp.Diff([]string{"read_b"}, srv.Exposed()); diff != "" {
		t.Errorf("Exposed (-want +got):\n%s", diff)
	}
}

type atomicBool struct {
	mu sync.Mutex
	v  bool
}

func (b *atomicBool) get() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.v
}

func (b *atomicBool) set(v bool) {
	b.mu.Lock()
	b.v = v
	b.mu.Unlock()
}
