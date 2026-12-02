package agentmcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/tools"
	"github.com/garymackenzie/blueprint/internal/hub/gateway"
	"github.com/garymackenzie/blueprint/internal/protocol/mcptunnel"
)

var (
	agentID = &agentv1.Identity{Fleet: "retail", Site: "lyon", Cluster: "edge"}
	otherID = &agentv1.Identity{Fleet: "retail", Site: "paris", Cluster: "edge"}
)

// fakeTunnels stands in for the gateway: each connected agent is a real
// agent tool server, whose replies come back through the LocalRouter as
// from its tunnel.
type fakeTunnels struct {
	mu     sync.Mutex
	agents map[string]*tools.Server
}

func (f *fakeTunnels) agent(id *agentv1.Identity) *tools.Server {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.agents[key(id)]
}

func (f *fakeTunnels) Send(ctx context.Context, id *agentv1.Identity, fr *agentv1.Frame) error {
	a := f.agent(id)
	if a == nil {
		return gateway.ErrNotConnected
	}
	a.HandleFrame(ctx, fr)
	return nil
}

func (f *fakeTunnels) Connected(id *agentv1.Identity) bool { return f.agent(id) != nil }

type noArgs struct{}

// slowTool blocks until released or cancelled, recording a cancellation
// and how many calls started.
type slowTool struct {
	release   chan struct{}
	cancelled chan struct{}
	started   atomic.Int32
}

func (s *slowTool) tool() tools.Tool {
	return tools.Tool{Name: "slow", Class: tools.ReadOnly, Add: func(srv *mcp.Server) {
		mcp.AddTool(srv, &mcp.Tool{Name: "slow"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ noArgs) (*mcp.CallToolResult, map[string]any, error) {
			s.started.Add(1)
			select {
			case <-s.release:
			case <-ctx.Done():
				close(s.cancelled)
			}
			return nil, map[string]any{}, nil
		})
	}}
}

type env struct {
	router  *LocalRouter
	tunnels *fakeTunnels
	client  *Client
	slow    *slowTool
	now     func() time.Time
	advance func(time.Duration)
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{tunnels: &fakeTunnels{agents: map[string]*tools.Server{}}, slow: &slowTool{release: make(chan struct{}), cancelled: make(chan struct{})}}
	e.router = &LocalRouter{Tunnels: e.tunnels}
	var mu sync.Mutex
	clock := time.Unix(1000, 0)
	e.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
	e.advance = func(d time.Duration) { mu.Lock(); clock = clock.Add(d); mu.Unlock() }
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	t.Cleanup(func() { cancel(); close(e.slow.release); wg.Wait() })
	for _, id := range []*agentv1.Identity{agentID, otherID} {
		st := tools.Tool{Name: "whoami", Class: tools.ReadOnly, Add: func(srv *mcp.Server) {
			mcp.AddTool(srv, &mcp.Tool{Name: "whoami"}, func(context.Context, *mcp.CallToolRequest, noArgs) (*mcp.CallToolResult, map[string]string, error) {
				return nil, map[string]string{"site": id.GetSite()}, nil
			})
		}}
		srv, err := tools.New(tools.Config{
			Tools: []tools.Tool{st, e.slow.tool()},
			Send: func(_ context.Context, m *agentv1.McpMessage) error {
				e.router.Deliver(proto.Clone(id).(*agentv1.Identity), m)
				return nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		wg.Go(func() { _ = srv.Run(ctx) })
		e.tunnels.agents[key(id)] = srv
	}
	e.client = New(Config{Router: e.router, Now: e.now})
	wg.Go(func() { _ = e.client.Run(ctx) })
	waitFor(t, "client running", func() bool {
		e.client.mu.Lock()
		defer e.client.mu.Unlock()
		return e.client.ctx != nil
	})
	// The agents' Run sets their context; give them a moment.
	waitFor(t, "agents running", func() bool { _, err := e.client.Tools(ctx, agentID); return err == nil })
	return e
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func site(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if res.IsError {
		t.Fatalf("tool error: %+v", res.Content)
	}
	data, _ := json.Marshal(res.StructuredContent)
	var out map[string]string
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out["site"]
}

func TestCallsReuseOneSessionPerAgent(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	list, err := e.client.Tools(ctx, agentID)
	if err != nil || len(list) != 2 {
		t.Fatalf("tools: %v %v", list, err)
	}
	for range 3 {
		res, callErr := e.client.Call(ctx, agentID, "whoami", nil, 0)
		if callErr != nil {
			t.Fatal(callErr)
		}
		if got := site(t, res); got != "lyon" {
			t.Fatalf("site = %q", got)
		}
	}
	res, err := e.client.Call(ctx, otherID, "whoami", nil, 0)
	if err != nil || site(t, res) != "paris" {
		t.Fatalf("other agent: %v %v", res, err)
	}
	if got := e.client.Sessions(); got != 2 {
		t.Fatalf("client sessions = %d, want one per agent", got)
	}
	if got := e.tunnels.agent(agentID).Sessions(); got != 1 {
		t.Fatalf("agent sessions = %d, want 1", got)
	}
	// An unknown tool is a JSON-RPC error from the agent, not a transport
	// failure: the hub API reports it as the tool's error.
	_, err = e.client.Call(ctx, agentID, "nope", nil, 0)
	var rpcErr *jsonrpc.Error
	if !errors.As(err, &rpcErr) || !strings.Contains(rpcErr.Message, "unknown tool") {
		t.Fatalf("unknown tool: %v", err)
	}
}

func TestOfflineAndNotRunning(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	_, err := e.client.Call(t.Context(), &agentv1.Identity{Fleet: "retail", Site: "gone", Cluster: "edge"}, "whoami", nil, 0)
	if !errors.Is(err, ErrAgentOffline) {
		t.Fatalf("offline agent: %v", err)
	}
	idle := New(Config{Router: e.router})
	if _, err = idle.Tools(t.Context(), agentID); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("before Run: %v", err)
	}
}

func TestSessionReopensAfterAgentForgetsIt(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	if _, err := e.client.Call(ctx, agentID, "whoami", nil, 0); err != nil {
		t.Fatal(err)
	}
	// The agent's tunnel dropped and came back: it forgot every session. The
	// next call still works (with the 2026-07-28 protocol a call carries its
	// own metadata, so the agent serves it in a fresh session).
	e.tunnels.agent(agentID).Reset()
	res, err := e.client.Call(ctx, agentID, "whoami", nil, 0)
	if err != nil || site(t, res) != "lyon" {
		t.Fatalf("call after the agent forgot the session: %v %v", res, err)
	}
	if got := e.tunnels.agent(agentID).Sessions(); got != 1 {
		t.Fatalf("agent sessions = %d", got)
	}
}

func TestRepliesFromAnotherAgentAreDropped(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	ctx := t.Context()
	if _, err := e.client.Call(ctx, agentID, "whoami", nil, 0); err != nil {
		t.Fatal(err)
	}
	e.client.mu.Lock()
	stream := e.client.sessions[key(agentID)].s.conn.SessionID()
	e.client.mu.Unlock()
	// Another agent tries to end (or answer in) lyon's stream.
	e.router.Deliver(otherID, &agentv1.McpMessage{StreamId: stream, End: true})
	e.router.Deliver(otherID, &agentv1.McpMessage{StreamId: stream, Jsonrpc: []byte(`{"jsonrpc":"2.0","id":99,"result":{}}`)})
	e.client.mu.Lock()
	conn := e.client.sessions[key(agentID)].s.conn
	e.client.mu.Unlock()
	if closed(conn) {
		t.Fatal("another agent closed the session")
	}
	res, err := e.client.Call(ctx, agentID, "whoami", nil, 0)
	if err != nil || site(t, res) != "lyon" {
		t.Fatalf("call after the spoof: %v %v", res, err)
	}
}

func TestTimeoutCancelsOnTheAgent(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	start := time.Now()
	_, err := e.client.Call(t.Context(), agentID, "slow", nil, 100*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("slow call: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("timeout not applied")
	}
	select {
	case <-e.slow.cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("the agent's tool was not cancelled")
	}
	// The session survives a cancelled call.
	if _, err = e.client.Call(t.Context(), agentID, "whoami", nil, 0); err != nil {
		t.Fatal(err)
	}
}

func TestIdleSessionsClose(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if _, err := e.client.Call(t.Context(), agentID, "whoami", nil, 0); err != nil {
		t.Fatal(err)
	}
	e.advance(DefaultIdleTimeout + time.Second)
	e.client.closeIdle()
	if got := e.client.Sessions(); got != 0 {
		t.Fatalf("sessions after idle = %d", got)
	}
	waitFor(t, "the agent to close its end", func() bool { return e.tunnels.agent(agentID).Sessions() == 0 })
}

func TestLocalRouter(t *testing.T) {
	t.Parallel()
	r := &LocalRouter{Tunnels: &fakeTunnels{agents: map[string]*tools.Server{}}}
	stop, err := r.ListenMCP("s", func(*agentv1.Identity, *agentv1.McpMessage) {})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.ListenMCP("s", nil); !errors.Is(err, ErrDuplicateStream) {
		t.Fatalf("duplicate listener: %v", err)
	}
	stop()
	r.Deliver(agentID, &agentv1.McpMessage{StreamId: "s"}) // no listener: dropped
	if err = r.Reachable(t.Context(), agentID); !errors.Is(err, ErrAgentOffline) {
		t.Fatalf("Reachable: %v", err)
	}
	if err = r.SendMCP(t.Context(), agentID, &agentv1.McpMessage{}); !errors.Is(err, ErrAgentOffline) {
		t.Fatalf("send to a missing agent: %v", err)
	}
}

// endsFirstCall ends the stream when the first tool call is sent, as an
// agent would if it closed the session just then. With deliver, the call
// reaches the agent first; without, the tunnel refuses it.
type endsFirstCall struct {
	*LocalRouter
	deliver bool
	once    sync.Once
}

func (r *endsFirstCall) SendMCP(ctx context.Context, id *agentv1.Identity, m *agentv1.McpMessage) error {
	first := false
	if strings.Contains(string(m.GetJsonrpc()), `"tools/call"`) {
		r.once.Do(func() { first = true })
	}
	if !first {
		return r.LocalRouter.SendMCP(ctx, id, m)
	}
	var err error
	if r.deliver {
		err = r.LocalRouter.SendMCP(ctx, id, m)
	}
	r.Deliver(id, &agentv1.McpMessage{StreamId: m.GetStreamId(), End: true})
	if !r.deliver {
		return mcptunnel.ErrClosed
	}
	return err
}

// A call is retried on a new session only if it never left this replica: once
// the agent may have it, running it again could repeat a change (#62).
func TestRetryAfterTheStreamCloses(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		deliver     bool
		wantRetried bool
	}{
		{name: "the call never left: retried", deliver: false, wantRetried: true},
		{name: "the agent got the call: not retried", deliver: true, wantRetried: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t)
			c := New(Config{Router: &endsFirstCall{LocalRouter: e.router, deliver: tt.deliver}})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go func() { _ = c.Run(ctx) }()
			waitFor(t, "client running", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.ctx != nil })
			done := make(chan error, 1)
			go func() {
				_, err := c.Call(ctx, agentID, "slow", nil, 2*time.Second)
				done <- err
			}()
			if tt.wantRetried {
				// The retry reaches the agent and blocks there until released.
				waitFor(t, "the retried call to start", func() bool { return e.slow.started.Load() == 1 })
				if c.Sessions() != 1 {
					t.Fatalf("sessions = %d, want the reopened one", c.Sessions())
				}
				return
			}
			err := <-done
			if !errors.Is(err, mcp.ErrConnectionClosed) {
				t.Fatalf("err = %v, want ErrConnectionClosed", err)
			}
			waitFor(t, "the call to reach the agent", func() bool { return e.slow.started.Load() >= 1 })
			time.Sleep(50 * time.Millisecond)
			if n := e.slow.started.Load(); n != 1 {
				t.Fatalf("the tool ran %d times, want once", n)
			}
		})
	}
}

// failingRouter fails at a chosen step.
type failingRouter struct {
	listenErr, sendErr error
}

func (failingRouter) Reachable(context.Context, *agentv1.Identity) error { return nil }

func (r failingRouter) SendMCP(context.Context, *agentv1.Identity, *agentv1.McpMessage) error {
	return r.sendErr
}

func (r failingRouter) ListenMCP(string, func(*agentv1.Identity, *agentv1.McpMessage)) (func(), error) {
	return func() {}, r.listenErr
}

func TestOpenFailures(t *testing.T) {
	t.Parallel()
	boom := errors.New("boom")
	for name, r := range map[string]failingRouter{
		"listen fails": {listenErr: boom},
		"send fails":   {sendErr: boom},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := New(Config{Router: r})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go func() { _ = c.Run(ctx) }()
			waitFor(t, "client running", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.ctx != nil })
			if _, err := c.Tools(ctx, agentID); err == nil {
				t.Fatal("Tools succeeded")
			}
			if got := c.Sessions(); got != 0 {
				t.Fatalf("a failed session was kept: %d", got)
			}
		})
	}
}

// Callers waiting on a session being opened give up with their context.
func TestWaitingForAnOpeningSession(t *testing.T) {
	t.Parallel()
	c := New(Config{Router: failingRouter{}})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { _ = c.Run(ctx) }()
	waitFor(t, "client running", func() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.ctx != nil })
	c.mu.Lock()
	c.sessions[key(agentID)] = &entry{ready: make(chan struct{})} // forever opening
	c.mu.Unlock()
	short, stop := context.WithTimeout(ctx, 20*time.Millisecond)
	defer stop()
	if _, err := c.Tools(short, agentID); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiting: %v", err)
	}
	c.closeIdle() // an opening entry is left alone
	if got := c.Sessions(); got != 1 {
		t.Fatalf("sessions = %d", got)
	}
}

// An agent that disconnects after its session opened is reported offline
// at once, not after a timeout on the old session.
func TestOfflineAfterSessionOpened(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if _, err := e.client.Call(t.Context(), agentID, "whoami", nil, 0); err != nil {
		t.Fatal(err)
	}
	e.tunnels.mu.Lock()
	gone := e.tunnels.agents[key(agentID)]
	delete(e.tunnels.agents, key(agentID))
	e.tunnels.mu.Unlock()
	defer func() { e.tunnels.mu.Lock(); e.tunnels.agents[key(agentID)] = gone; e.tunnels.mu.Unlock() }()
	start := time.Now()
	if _, err := e.client.Call(t.Context(), agentID, "whoami", nil, 0); !errors.Is(err, ErrAgentOffline) {
		t.Fatalf("call to a disconnected agent: %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("offline agent took a timeout to report")
	}
}
