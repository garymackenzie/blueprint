// Package agentmcp is the hub's MCP client for agents (ADR-0016): it lists
// an agent's tools and calls them over the agent's tunnel, from whichever
// hub replica the request arrived on.
//
// Messages travel through a Router: NATS between replicas (natsbus), or the
// local gateway when the hub runs as one replica (LocalRouter). Each agent
// gets one MCP session, reused while it is in use and reopened after the
// agent reconnects or ends it. Replies are accepted only from the agent the
// session was opened to, as verified by the gateway holding its tunnel.
package agentmcp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/protocol/mcptunnel"
)

// Timeouts.
const (
	DefaultCallTimeout = 30 * time.Second
	MaxCallTimeout     = 2 * time.Minute
	// DefaultIdleTimeout plus the sweep interval (a quarter of it) stays
	// under the agent's 5 minutes, so the hub closes an idle session before
	// the agent does.
	DefaultIdleTimeout = 3 * time.Minute
	minSweep           = 10 * time.Second
)

// Errors.
var (
	// ErrAgentOffline means no hub replica holds the agent's tunnel.
	ErrAgentOffline = errors.New("agent is not connected")
	// ErrNotRunning means Run hasn't started (or has stopped).
	ErrNotRunning = errors.New("agent MCP client is not running")
)

// Router carries MCP messages between this replica and agents.
type Router interface {
	// Reachable returns ErrAgentOffline if no replica holds id's tunnel.
	Reachable(ctx context.Context, id *agentv1.Identity) error
	// SendMCP delivers m to the agent, through whichever replica holds its
	// tunnel.
	SendMCP(ctx context.Context, id *agentv1.Identity, m *agentv1.McpMessage) error
	// ListenMCP passes agents' messages for stream to fn until stop is
	// called. from is the sending agent's identity as verified by the
	// gateway holding its tunnel.
	ListenMCP(stream string, fn func(from *agentv1.Identity, m *agentv1.McpMessage)) (stop func(), err error)
}

// Config configures a Client.
type Config struct {
	Router Router
	// Version is the hub build, reported to agents.
	Version     string
	IdleTimeout time.Duration
	Log         *slog.Logger
	Now         func() time.Time
}

// Client calls agents' MCP tools. Safe for concurrent use.
type Client struct {
	cfg Config
	mcp *mcp.Client

	mu       sync.Mutex
	ctx      context.Context // set by Run; sessions live within it
	sessions map[string]*entry
}

// entry is an agent's session, or one being opened.
type entry struct {
	ready chan struct{} // closed once opened (or failed)
	s     *session
	err   error
}

type session struct {
	cs   *mcp.ClientSession
	conn *mcptunnel.Conn
	stop func()
}

// New returns a Client; call Run before using it.
func New(cfg Config) *Client {
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = DefaultIdleTimeout
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Client{
		cfg:      cfg,
		mcp:      mcp.NewClient(&mcp.Implementation{Name: "blueprint-hub", Version: cfg.Version}, nil),
		sessions: map[string]*entry{},
	}
}

// Run keeps sessions until ctx ends, closing idle ones.
func (c *Client) Run(ctx context.Context) error {
	c.mu.Lock()
	c.ctx = ctx
	c.mu.Unlock()
	t := time.NewTicker(max(c.cfg.IdleTimeout/4, minSweep))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			c.closeMatching(func(*session) bool { return true })
			return nil
		case <-t.C:
			c.closeIdle()
		}
	}
}

func (c *Client) closeIdle() {
	cutoff := c.cfg.Now().Add(-c.cfg.IdleTimeout)
	c.closeMatching(func(s *session) bool { return s.conn.LastUsed().Before(cutoff) })
}

func (c *Client) closeMatching(match func(*session) bool) {
	c.mu.Lock()
	var closing []*session
	for key, e := range c.sessions {
		select {
		case <-e.ready:
		default:
			continue // still opening
		}
		if e.s != nil && match(e.s) {
			closing = append(closing, e.s)
			delete(c.sessions, key)
		}
	}
	c.mu.Unlock()
	for _, s := range closing {
		c.closeSession(s)
	}
}

func (c *Client) closeSession(s *session) {
	if err := s.cs.Close(); err != nil {
		c.cfg.Log.Debug("closing agent mcp session", "stream", s.conn.SessionID(), "err", err)
	}
	s.stop()
}

// Tools lists the tools the agent exposes, within DefaultCallTimeout.
func (c *Client) Tools(ctx context.Context, id *agentv1.Identity) ([]*mcp.Tool, error) {
	ctx, cancel := context.WithTimeout(ctx, DefaultCallTimeout)
	defer cancel()
	var tools []*mcp.Tool
	err := c.withSession(ctx, id, retryIdempotent, func(cs *mcp.ClientSession) error {
		tools = nil
		for t, err := range cs.Tools(ctx, nil) {
			if err != nil {
				return err
			}
			tools = append(tools, t)
		}
		return nil
	})
	return tools, err
}

// Call calls an agent's tool with args, within timeout (DefaultCallTimeout
// if zero, at most MaxCallTimeout). A tool's own failure is a result with
// IsError set, not an error. If the session closes while the call is in
// flight, the call is repeated on a new session only if it never left this
// replica; otherwise the error is returned (the tool may have run).
func (c *Client) Call(ctx context.Context, id *agentv1.Identity, tool string, args map[string]any, timeout time.Duration) (*mcp.CallToolResult, error) {
	if timeout <= 0 {
		timeout = DefaultCallTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, min(timeout, MaxCallTimeout))
	defer cancel()
	var res *mcp.CallToolResult
	err := c.withSession(ctx, id, retryUnsent, func(cs *mcp.ClientSession) error {
		var err error
		res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
		return err
	})
	return res, err
}

// retry says when withSession may run f again on a new session.
type retry int

const (
	// retryIdempotent: whenever the session closed under f (listing tools).
	retryIdempotent retry = iota
	// retryUnsent: only if nothing went out on the session while f ran, so
	// the agent can't have received the request (tool calls, #62). A call
	// the agent may have received is never repeated: it could repeat a
	// change. Another call sending on the session at the same time also
	// prevents the retry, which errs on the safe side.
	retryUnsent
)

// withSession runs f on the agent's session. If the session turns out to be
// closed (the agent reconnected or ended it), it opens a new one and runs f
// once more, as r allows.
func (c *Client) withSession(ctx context.Context, id *agentv1.Identity, r retry, f func(*mcp.ClientSession) error) error {
	for attempt := 0; ; attempt++ {
		s, err := c.session(ctx, id)
		if err != nil {
			return err
		}
		sent := s.conn.Sent()
		err = f(s.cs)
		if err == nil || attempt > 0 {
			return err
		}
		switch {
		case r == retryUnsent && s.conn.Sent() == sent && closed(s.conn):
			// Nothing left: the stream closed before the request went out.
		case r == retryIdempotent && errors.Is(err, mcp.ErrConnectionClosed):
		default:
			return err
		}
		c.drop(id, s)
	}
}

// session returns the agent's open session, opening one if needed. It
// checks first that some replica holds the agent's tunnel, so a call to an
// agent that went offline fails at once rather than timing out on a session
// opened before.
func (c *Client) session(ctx context.Context, id *agentv1.Identity) (*session, error) {
	if err := c.cfg.Router.Reachable(ctx, id); err != nil {
		return nil, err
	}
	key := key(id)
	c.mu.Lock()
	base := c.ctx
	if base == nil || base.Err() != nil {
		c.mu.Unlock()
		return nil, ErrNotRunning
	}
	if e, ok := c.sessions[key]; ok {
		c.mu.Unlock()
		select {
		case <-e.ready:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		if e.err == nil && !closed(e.s.conn) {
			return e.s, nil
		}
		c.forget(key, e)
		return c.session(ctx, id)
	}
	e := &entry{ready: make(chan struct{})}
	c.sessions[key] = e
	c.mu.Unlock()

	s, err := c.open(ctx, base, id)
	c.mu.Lock()
	if err == nil && base.Err() != nil {
		// Run stopped while this opened: its sweep has already been.
		c.mu.Unlock()
		c.closeSession(s)
		s, err = nil, ErrNotRunning
		c.mu.Lock()
	}
	e.s, e.err = s, err
	c.mu.Unlock()
	close(e.ready)
	if err != nil {
		c.forget(key, e)
	}
	return s, err
}

func closed(conn *mcptunnel.Conn) bool {
	select {
	case <-conn.Done():
		return true
	default:
		return false
	}
}

// drop forgets s if it is still id's session, and closes it.
func (c *Client) drop(id *agentv1.Identity, s *session) {
	key := key(id)
	c.mu.Lock()
	if e, ok := c.sessions[key]; ok && e.s == s {
		delete(c.sessions, key)
	}
	c.mu.Unlock()
	c.closeSession(s)
}

// forget removes e if it is still the entry for key, closing its session.
func (c *Client) forget(key string, e *entry) {
	c.mu.Lock()
	if c.sessions[key] == e {
		delete(c.sessions, key)
	}
	s := e.s
	c.mu.Unlock()
	if s != nil {
		c.closeSession(s)
	}
}

// open starts a session to id: ctx (at most DefaultCallTimeout) bounds the
// handshake, base the session.
func (c *Client) open(ctx, base context.Context, id *agentv1.Identity) (*session, error) {
	ctx, cancel := context.WithTimeout(ctx, DefaultCallTimeout)
	defer cancel()
	stream := mcptunnel.NewStreamID()
	conn, err := mcptunnel.New(base, stream, func(ctx context.Context, m *agentv1.McpMessage) error {
		return c.cfg.Router.SendMCP(ctx, id, m)
	}, mcptunnel.Options{Now: c.cfg.Now})
	if err != nil {
		return nil, err
	}
	stop, err := c.cfg.Router.ListenMCP(stream, func(from *agentv1.Identity, m *agentv1.McpMessage) {
		if !proto.Equal(from, id) {
			// Only the agent the session was opened to may answer in it.
			c.cfg.Log.WarnContext(base, "dropping an MCP reply from another agent", "stream", stream, "want", key(id), "from", key(from))
			return
		}
		if deliverErr := conn.Deliver(m); deliverErr != nil {
			c.cfg.Log.DebugContext(base, "mcp reply not delivered", "stream", stream, "err", deliverErr)
		}
	})
	if err != nil {
		conn.PeerClosed()
		return nil, fmt.Errorf("listening for agent replies: %w", err)
	}
	cs, err := c.mcp.Connect(ctx, conn, nil)
	if err != nil {
		_ = conn.Close()
		stop()
		return nil, fmt.Errorf("opening an MCP session to the agent: %w", err)
	}
	return &session{cs: cs, conn: conn, stop: stop}, nil
}

// Sessions is how many sessions are open or opening.
func (c *Client) Sessions() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.sessions)
}

// key identifies an agent: fleet/site/cluster/node.
func key(id *agentv1.Identity) string {
	return id.GetFleet() + "/" + id.GetSite() + "/" + id.GetCluster() + "/" + id.GetNode()
}
