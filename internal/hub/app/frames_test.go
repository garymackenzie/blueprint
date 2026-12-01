package app

import (
	"context"
	"log/slog"
	"testing"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/agentmcp"
	"github.com/garymackenzie/blueprint/internal/hub/gateway"
	"github.com/garymackenzie/blueprint/internal/hub/natsbus"
)

// Without NATS, an agent's MCP message reaches this replica's session
// listener, stamped with the tunnel's identity, and never goes to ingest.
func TestAgentFramesRoutesMCPLocally(t *testing.T) {
	t.Parallel()
	local := &agentmcp.LocalRouter{}
	id := &agentv1.Identity{Fleet: "retail", Site: "lyon", Cluster: "edge"}
	stream := "0123456789abcdef0123456789abcdef"
	got := make(chan *agentv1.Identity, 1)
	stop, err := local.ListenMCP(stream, func(from *agentv1.Identity, _ *agentv1.McpMessage) { got <- from })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	handle := agentFrames(func() *natsbus.Bus { return nil }, local, nil, slog.New(slog.DiscardHandler))
	handle(context.Background(), gateway.Conn{Identity: id}, &agentv1.Frame{Body: &agentv1.Frame_Mcp{Mcp: &agentv1.McpMessage{StreamId: stream}}})
	select {
	case from := <-got:
		if !proto.Equal(from, id) {
			t.Fatalf("from = %v", from)
		}
	default:
		t.Fatal("MCP message not delivered")
	}
	// Frames that are neither MCP nor state are ignored (ingest is nil here).
	handle(context.Background(), gateway.Conn{Identity: id}, &agentv1.Frame{Body: &agentv1.Frame_Ack{Ack: &agentv1.Ack{}}})
}
