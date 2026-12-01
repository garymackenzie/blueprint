// Package tools is the agent's MCP server (ADR-0002, ADR-0016): the tools
// the hub can call over the tunnel, the sessions the hub opens to call them,
// and the hub's tool policy, which decides which tools are exposed.
//
// The hub is the MCP client and opens sessions (streams) over the tunnel;
// the agent serves each with the official MCP SDK through mcptunnel. Limits
// keep the agent's footprint small: a few concurrent sessions (the least
// recently used is closed to make room), an idle timeout, and a cap on
// concurrent tool calls.
//
// Which tools are exposed is the hub's decision (ToolPolicy frames); without
// one, the agent exposes its read-only tools. Read-write tools need the
// policy to allow them, and a site can forbid them locally whatever the hub
// says (NeverAllowWrite, ADR-0016 option A).
package tools

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/protocol/mcptunnel"
)

// Class says what a tool may do.
type Class int

// Tool classes.
const (
	// ReadOnly tools only read. They are exposed unless the policy disables
	// them.
	ReadOnly Class = iota
	// ReadWrite tools change something. They are exposed only when the policy
	// allows read-write tools and the site doesn't forbid them; each write
	// still needs a hub-signed action envelope (phase 4).
	ReadWrite
)

// Tool is one tool the agent can expose.
type Tool struct {
	Name  string
	Class Class
	// Add registers the tool on s, normally mcp.AddTool with its typed
	// handler. It is called again whenever the policy re-exposes the tool.
	Add func(s *mcp.Server)
}

// Capabilities the agent reports in Hello.
const (
	CapabilityMCP         = "mcp"
	CapabilityWriteLocked = "mcp.write-locked"
)

// Defaults.
const (
	DefaultMaxSessions  = 8
	DefaultIdleTimeout  = 5 * time.Minute
	DefaultMaxCalls     = 4
	implementationName  = "blueprint-agent"
	minSweepInterval    = 10 * time.Second
	workQueue           = 32
	refusedStreamReason = "stream unknown to the agent: open a new session"
)

// ErrDuplicateTool is returned by New when two tools share a name.
var ErrDuplicateTool = errors.New("duplicate tool name")

// Config configures a Server.
type Config struct {
	Tools []Tool
	// NeverAllowWrite forbids read-write tools whatever the hub's policy
	// says: the site's local ceiling (ADR-0016).
	NeverAllowWrite bool
	// Send delivers MCP messages to the hub (the tunnel).
	Send mcptunnel.SendFunc
	// MaxSessions, IdleTimeout and MaxCalls default to DefaultMaxSessions,
	// DefaultIdleTimeout and DefaultMaxCalls.
	MaxSessions int
	IdleTimeout time.Duration
	MaxCalls    int
	// Version is the agent build, reported to MCP clients.
	Version string
	Log     *slog.Logger
	Now     func() time.Time
}

// Server serves the hub's MCP sessions. Safe for concurrent use.
type Server struct {
	cfg   Config
	srv   *mcp.Server
	tools map[string]Tool
	calls chan struct{} // tool-call slots
	// work is done by Run, off the tunnel's read loop: closing evicted
	// sessions (which waits for their calls) and refusing unknown streams.
	work chan func()
	// policyMu serialises policy changes, which call into the SDK (and so
	// the network) without holding mu.
	policyMu sync.Mutex

	mu       sync.Mutex
	ctx      context.Context // set by Run; sessions live within it
	sessions map[string]*session
	policy   *agentv1.ToolPolicy // nil until the hub sends one
	exposed  map[string]bool
}

type session struct {
	conn *mcptunnel.Conn
	ss   *mcp.ServerSession // nil while connecting
}

// New returns a server exposing the read-only tools in cfg (the default
// policy) until the hub sends a policy.
func New(cfg Config) (*Server, error) {
	if cfg.MaxSessions <= 0 {
		cfg.MaxSessions = DefaultMaxSessions
	}
	if cfg.IdleTimeout <= 0 {
		cfg.IdleTimeout = DefaultIdleTimeout
	}
	if cfg.MaxCalls <= 0 {
		cfg.MaxCalls = DefaultMaxCalls
	}
	if cfg.Log == nil {
		cfg.Log = slog.New(slog.DiscardHandler)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	s := &Server{
		cfg: cfg, tools: map[string]Tool{}, calls: make(chan struct{}, cfg.MaxCalls), work: make(chan func(), workQueue),
		sessions: map[string]*session{}, exposed: map[string]bool{},
	}
	for _, t := range cfg.Tools {
		if _, dup := s.tools[t.Name]; dup {
			return nil, fmt.Errorf("%w: %s", ErrDuplicateTool, t.Name)
		}
		s.tools[t.Name] = t
	}
	s.srv = mcp.NewServer(&mcp.Implementation{Name: implementationName, Version: cfg.Version}, &mcp.ServerOptions{
		// Tools only: no logging capability (the SDK's default).
		Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{ListChanged: true}},
	})
	s.srv.AddReceivingMiddleware(s.limitCalls)
	s.expose(nil)
	return s, nil
}

// Capabilities are what Hello reports about MCP.
func (s *Server) Capabilities() []string {
	caps := []string{CapabilityMCP}
	if s.cfg.NeverAllowWrite {
		caps = append(caps, CapabilityWriteLocked)
	}
	return caps
}

// HandleFrame handles McpMessage and ToolPolicy frames from the hub and
// reports whether f was one. It never blocks for long: it runs on the
// tunnel's read loop.
func (s *Server) HandleFrame(ctx context.Context, f *agentv1.Frame) bool {
	switch b := f.GetBody().(type) {
	case *agentv1.Frame_Mcp:
		s.handleMCP(ctx, b.Mcp)
	case *agentv1.Frame_ToolPolicy:
		s.ApplyPolicy(ctx, b.ToolPolicy)
	default:
		return false
	}
	return true
}

func (s *Server) handleMCP(ctx context.Context, m *agentv1.McpMessage) {
	id := m.GetStreamId()
	if !mcptunnel.ValidStreamID(id) {
		s.cfg.Log.DebugContext(ctx, "dropping mcp message with an invalid stream id")
		return
	}
	s.mu.Lock()
	if sess := s.sessions[id]; sess != nil {
		s.mu.Unlock()
		if err := sess.conn.Deliver(m); err != nil {
			s.cfg.Log.DebugContext(ctx, "mcp message not delivered", "stream", id, "err", err)
		}
		return
	}
	if m.GetEnd() {
		s.mu.Unlock()
		return
	}
	base := s.ctx
	if base == nil || base.Err() != nil || !startsSession(m.GetJsonrpc()) {
		s.mu.Unlock()
		// A stream the agent doesn't know (it restarted, or closed it): say
		// so at once rather than leaving the hub to time out.
		s.cfg.Log.DebugContext(ctx, "refusing mcp message", "stream", id, "reason", refusedStreamReason)
		s.later(ctx, func(ctx context.Context) {
			if err := s.cfg.Send(ctx, &agentv1.McpMessage{StreamId: id, End: true}); err != nil {
				s.cfg.Log.DebugContext(ctx, "refusing mcp stream", "stream", id, "err", err)
			}
		}, nil)
		return
	}
	var evict *session
	if len(s.sessions) >= s.cfg.MaxSessions {
		evict = s.leastRecentLocked()
	}
	var conn *mcptunnel.Conn
	conn, err := mcptunnel.New(base, id, s.cfg.Send, mcptunnel.Options{ //nolint:contextcheck // the stream outlives this frame: it lives within Run's context
		Now: s.cfg.Now, OnClose: func() { s.forget(id, conn) },
	})
	if err != nil { // the id was validated above
		s.mu.Unlock()
		return
	}
	sess := &session{conn: conn}
	s.sessions[id] = sess
	s.mu.Unlock()
	if evict != nil {
		// Closing waits for the session's calls: not on the read loop. If
		// the queue is full, drop it without telling the hub (its next
		// message on that stream is refused).
		s.later(ctx, func(context.Context) { evict.close() }, evict.drop)
	}
	if err = conn.Deliver(m); err != nil {
		return
	}
	ss, err := s.srv.Connect(base, conn, nil) //nolint:contextcheck // the session outlives this frame: it lives within Run's context
	if err != nil {
		s.cfg.Log.WarnContext(ctx, "starting mcp session", "stream", id, "err", err)
		_ = conn.Close()
		return
	}
	s.mu.Lock()
	sess.ss = ss
	s.mu.Unlock()
	s.cfg.Log.DebugContext(ctx, "mcp session opened", "stream", id)
}

// startsSession reports whether data may open a stream: a request with an
// ID (initialize, server/discover, or with the 2026-07-28 protocol any
// request carrying its own protocol metadata). A response or notification
// for a stream the agent doesn't know is refused.
func startsSession(data []byte) bool {
	msg, err := jsonrpc.DecodeMessage(data)
	if err != nil {
		return false
	}
	req, ok := msg.(*jsonrpc.Request)
	return ok && req.IsCall()
}

func (s *Server) forget(id string, conn *mcptunnel.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sess := s.sessions[id]; sess != nil && sess.conn == conn {
		delete(s.sessions, id)
	}
}

func (s *Server) leastRecentLocked() *session {
	var lru *session
	for _, sess := range s.sessions {
		if lru == nil || sess.conn.LastUsed().Before(lru.conn.LastUsed()) {
			lru = sess
		}
	}
	return lru
}

// close ends the session and tells the hub.
func (sess *session) close() {
	_ = sess.conn.Close()
	if sess.ss != nil {
		_ = sess.ss.Close()
	}
}

// drop ends the session without telling the hub (the tunnel is gone).
func (sess *session) drop() {
	sess.conn.PeerClosed()
	if sess.ss != nil {
		_ = sess.ss.Close()
	}
}

// Reset forgets every session without telling the hub: the tunnel dropped,
// and the hub opens new sessions after it reconnects. The policy is kept.
func (s *Server) Reset() {
	for _, sess := range s.takeSessions(func(*session) bool { return true }) {
		sess.drop()
	}
}

func (s *Server) takeSessions(match func(*session) bool) []*session {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*session
	for id, sess := range s.sessions {
		if match(sess) {
			out = append(out, sess)
			delete(s.sessions, id)
		}
	}
	return out
}

// Sessions is how many sessions are open.
func (s *Server) Sessions() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions)
}

// later queues f for Run, without blocking. If the queue is full, it runs
// fallback instead (if any), which must not block.
func (s *Server) later(ctx context.Context, f func(context.Context), fallback func()) {
	work := func() { f(ctx) }
	select {
	case s.work <- work:
	default:
		s.cfg.Log.DebugContext(ctx, "mcp work queue full")
		if fallback != nil {
			fallback()
		}
	}
}

// Run serves sessions until ctx ends, closing idle ones and doing work
// queued off the tunnel's read loop.
func (s *Server) Run(ctx context.Context) error {
	s.mu.Lock()
	s.ctx = ctx
	s.mu.Unlock()
	every := max(s.cfg.IdleTimeout/5, minSweepInterval)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			s.Reset()
			return nil
		case <-t.C:
			s.closeIdle()
		case f := <-s.work:
			f()
		}
	}
}

func (s *Server) closeIdle() {
	cutoff := s.cfg.Now().Add(-s.cfg.IdleTimeout)
	for _, sess := range s.takeSessions(func(sess *session) bool { return sess.conn.LastUsed().Before(cutoff) }) {
		sess.close()
	}
}

// ApplyPolicy exposes the tools p allows. A policy older than the one held
// is ignored (it can arrive late through another hub replica).
func (s *Server) ApplyPolicy(ctx context.Context, p *agentv1.ToolPolicy) {
	s.policyMu.Lock()
	defer s.policyMu.Unlock()
	s.mu.Lock()
	if held := s.policy; held != nil && p.GetVersion() < held.GetVersion() {
		s.mu.Unlock()
		s.cfg.Log.DebugContext(ctx, "ignoring an older tool policy", "version", p.GetVersion(), "held", held.GetVersion())
		return
	}
	s.policy = p
	s.mu.Unlock()
	changed, exposed := s.expose(p)
	if p.GetAllowReadWrite() && s.cfg.NeverAllowWrite {
		s.cfg.Log.DebugContext(ctx, "the hub allows read-write tools, but this site forbids them locally", "version", p.GetVersion())
	}
	// The hub resends its policy on every connect: say so at info level
	// only when the exposed tools change.
	level := slog.LevelDebug
	if changed {
		level = slog.LevelInfo
	}
	s.cfg.Log.Log(ctx, level, "tool policy applied", "version", p.GetVersion(), "tools", exposed, "write_locked", s.cfg.NeverAllowWrite)
}

// expose adds and removes tools to match policy p (nil: the default),
// reporting whether anything changed and what is now exposed. The SDK is
// called without holding mu: it notifies open sessions over the tunnel, and
// a failed write closes a session, which takes mu. Callers other than New
// hold policyMu.
func (s *Server) expose(p *agentv1.ToolPolicy) (bool, []string) {
	var add []Tool
	var remove []string
	s.mu.Lock()
	for _, name := range sortedNames(s.tools) {
		t := s.tools[name]
		want := s.allowed(p, t)
		switch {
		case want && !s.exposed[name]:
			add = append(add, t)
			s.exposed[name] = true
		case !want && s.exposed[name]:
			remove = append(remove, name)
			delete(s.exposed, name)
		}
	}
	exposed := s.exposedLocked()
	s.mu.Unlock()
	for _, t := range add {
		t.Add(s.srv)
	}
	if len(remove) > 0 {
		s.srv.RemoveTools(remove...)
	}
	return len(add)+len(remove) > 0, exposed
}

// allowed reports whether policy p (nil: the default) exposes t.
func (s *Server) allowed(p *agentv1.ToolPolicy, t Tool) bool {
	if slices.Contains(p.GetDisabledTools(), t.Name) {
		return false
	}
	switch t.Class {
	case ReadOnly:
		return true
	case ReadWrite:
		return p.GetAllowReadWrite() && !s.cfg.NeverAllowWrite
	}
	return false
}

func sortedNames(m map[string]Tool) []string {
	out := make([]string, 0, len(m))
	for name := range m {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// Exposed lists the exposed tools, sorted.
func (s *Server) Exposed() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exposedLocked()
}

func (s *Server) exposedLocked() []string {
	out := make([]string, 0, len(s.exposed))
	for name := range s.exposed {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// limitCalls bounds concurrent tool calls across all sessions.
func (s *Server) limitCalls(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if method != "tools/call" {
			return next(ctx, method, req)
		}
		select {
		case s.calls <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		defer func() { <-s.calls }()
		start := s.cfg.Now()
		res, err := next(ctx, method, req)
		name := ""
		if p, ok := req.GetParams().(*mcp.CallToolParamsRaw); ok {
			name = p.Name
		}
		s.cfg.Log.DebugContext(ctx, "tool called", "tool", name, "took", s.cfg.Now().Sub(start), "err", err)
		return res, err
	}
}
