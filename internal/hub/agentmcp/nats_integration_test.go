//go:build integration

package agentmcp_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/tools"
	"github.com/garymackenzie/blueprint/internal/hub/agentmcp"
	"github.com/garymackenzie/blueprint/internal/hub/gateway"
	"github.com/garymackenzie/blueprint/internal/hub/natsbus"
)

// holdingGateway is replica A's gateway: it holds one agent's tunnel, here
// a real agent tool server whose replies replica A publishes, as the hub's
// OnFrame does.
type holdingGateway struct {
	agent *tools.Server
}

func (g *holdingGateway) Send(ctx context.Context, _ *agentv1.Identity, f *agentv1.Frame) error {
	g.agent.HandleFrame(ctx, f)
	return nil
}

func (g *holdingGateway) Evict(*agentv1.Identity, string) {}

type noArgs struct{}

// TestCallThroughAnotherReplica: a call made on replica B reaches an agent
// whose tunnel replica A holds, and comes back, over real NATS.
func TestCallThroughAnotherReplica(t *testing.T) {
	url := os.Getenv("BP_TEST_NATS_URL")
	if url == "" {
		if os.Getenv("BP_REQUIRE_NATS") == "1" {
			t.Fatal("BP_TEST_NATS_URL is not set but BP_REQUIRE_NATS=1")
		}
		t.Skip("BP_TEST_NATS_URL not set")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	log := slog.New(slog.DiscardHandler)
	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix)
	ns := "mcp-" + hex.EncodeToString(suffix)

	busA, err := natsbus.Connect(ctx, url, "replica-a", log, natsbus.Namespace(ns))
	if err != nil {
		t.Fatal(err)
	}
	defer busA.Close()
	busB, err := natsbus.Connect(ctx, url, "replica-b", log, natsbus.Namespace(ns))
	if err != nil {
		t.Fatal(err)
	}
	defer busB.Close()

	id := &agentv1.Identity{Fleet: "retail", Site: "lyon", Cluster: "edge"}
	agent, err := tools.New(tools.Config{
		Tools: []tools.Tool{{Name: "whoami", Class: tools.ReadOnly, Add: func(s *mcp.Server) {
			mcp.AddTool(s, &mcp.Tool{Name: "whoami"}, func(context.Context, *mcp.CallToolRequest, noArgs) (*mcp.CallToolResult, map[string]string, error) {
				return nil, map[string]string{"site": "lyon"}, nil
			})
		}}},
		Send: func(ctx context.Context, m *agentv1.McpMessage) error { return busA.PublishMCP(ctx, id, m) },
	})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = agent.Run(ctx) }()
	if err = busA.Attach(&holdingGateway{agent: agent}); err != nil {
		t.Fatal(err)
	}
	busA.Connected(ctx, gateway.Conn{Identity: id, SessionID: "s1", Since: time.Now()})

	client := agentmcp.New(agentmcp.Config{Router: busB, Log: log})
	go func() { _ = client.Run(ctx) }()

	var res *mcp.CallToolResult
	deadline := time.Now().Add(10 * time.Second)
	for {
		res, err = client.Call(ctx, id, "whoami", nil, 2*time.Second)
		if err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond) // Run starting up
	}
	if err != nil {
		t.Fatalf("call through replica A: %v", err)
	}
	data, _ := json.Marshal(res.StructuredContent)
	if string(data) != `{"site":"lyon"}` {
		t.Fatalf("result = %s", data)
	}

	// Replica A publishes as the tunnel's identity: a message stamped as
	// another agent is dropped by the caller (the session keeps working).
	other := &agentv1.Identity{Fleet: "retail", Site: "paris", Cluster: "edge"}
	stop, err := busB.ListenMCP("0123456789abcdef0123456789abcdef", func(from *agentv1.Identity, _ *agentv1.McpMessage) {
		if from.GetSite() != "paris" {
			t.Errorf("identity header = %v, want paris", from)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if err = busA.PublishMCP(ctx, other, &agentv1.McpMessage{StreamId: "0123456789abcdef0123456789abcdef", End: true}); err != nil {
		t.Fatal(err)
	}
	if err = busA.PublishMCP(ctx, other, &agentv1.McpMessage{StreamId: "not.a.token"}); err == nil {
		t.Fatal("published on an invalid stream id")
	}

	// An agent no replica holds is reported offline at once.
	_, err = client.Call(ctx, other, "whoami", nil, 2*time.Second)
	if !errors.Is(err, agentmcp.ErrAgentOffline) {
		t.Fatalf("offline agent: %v", err)
	}
}
