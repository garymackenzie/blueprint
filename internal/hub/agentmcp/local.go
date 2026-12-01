package agentmcp

import (
	"context"
	"errors"
	"fmt"
	"sync"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/gateway"
)

// Tunnels is the local gateway (gateway.Gateway).
type Tunnels interface {
	Send(ctx context.Context, id *agentv1.Identity, f *agentv1.Frame) error
	Connected(id *agentv1.Identity) bool
}

// LocalRouter routes MCP messages through this replica's own gateway, for a
// hub running without NATS (one replica). Feed it agents' MCP frames with
// Deliver.
type LocalRouter struct {
	Tunnels Tunnels

	mu        sync.Mutex
	listeners map[string]func(*agentv1.Identity, *agentv1.McpMessage)
}

var _ Router = (*LocalRouter)(nil)

// Reachable implements Router.
func (r *LocalRouter) Reachable(_ context.Context, id *agentv1.Identity) error {
	if !r.Tunnels.Connected(id) {
		return ErrAgentOffline
	}
	return nil
}

// SendMCP implements Router. An agent whose tunnel is gone is
// ErrAgentOffline.
func (r *LocalRouter) SendMCP(ctx context.Context, id *agentv1.Identity, m *agentv1.McpMessage) error {
	err := r.Tunnels.Send(ctx, id, &agentv1.Frame{Body: &agentv1.Frame_Mcp{Mcp: m}})
	if errors.Is(err, gateway.ErrNotConnected) {
		return fmt.Errorf("%w: %w", ErrAgentOffline, err)
	}
	return err
}

// ErrDuplicateStream is returned when a stream already has a listener.
var ErrDuplicateStream = errors.New("stream already has a listener")

// ListenMCP implements Router.
func (r *LocalRouter) ListenMCP(stream string, fn func(*agentv1.Identity, *agentv1.McpMessage)) (func(), error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.listeners == nil {
		r.listeners = map[string]func(*agentv1.Identity, *agentv1.McpMessage){}
	}
	if _, dup := r.listeners[stream]; dup {
		return nil, ErrDuplicateStream
	}
	r.listeners[stream] = fn
	return func() {
		r.mu.Lock()
		delete(r.listeners, stream)
		r.mu.Unlock()
	}, nil
}

// Deliver hands an agent's MCP message (from its verified tunnel) to the
// stream's listener, if any.
func (r *LocalRouter) Deliver(from *agentv1.Identity, m *agentv1.McpMessage) {
	r.mu.Lock()
	fn := r.listeners[m.GetStreamId()]
	r.mu.Unlock()
	if fn != nil {
		fn(from, m)
	}
}
