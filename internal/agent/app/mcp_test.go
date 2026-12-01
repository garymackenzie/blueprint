package app

import (
	"context"
	"log/slog"
	"testing"

	"github.com/google/go-cmp/cmp"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/config"
	"github.com/garymackenzie/blueprint/internal/agent/observe"
	"github.com/garymackenzie/blueprint/internal/agent/tools"
	"github.com/garymackenzie/blueprint/internal/agent/tunnel"
)

func TestToolServerPerMode(t *testing.T) {
	t.Parallel()
	tests := []struct {
		mode       agentv1.AgentMode
		neverWrite bool
		want       []string
		wantCaps   []string
	}{
		{agentv1.AgentMode_AGENT_MODE_CLUSTER, false, []string{"get_cluster_info"}, []string{tools.CapabilityMCP}},
		{agentv1.AgentMode_AGENT_MODE_NODE, true, []string{"get_node_inventory"}, []string{tools.CapabilityMCP, tools.CapabilityWriteLocked}},
	}
	for _, tc := range tests {
		t.Run(tc.mode.String(), func(t *testing.T) {
			t.Parallel()
			tun := &tunnel.Client{}
			srv, err := toolServer(config.Config{Mode: tc.mode, MCPNeverAllowWrite: tc.neverWrite}, observe.NewState(), tun, slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatal(err)
			}
			if diff := cmp.Diff(tc.want, srv.Exposed()); diff != "" {
				t.Errorf("tools (-want +got):\n%s", diff)
			}
			if diff := cmp.Diff(tc.wantCaps, tun.Capabilities); diff != "" {
				t.Errorf("Hello capabilities (-want +got):\n%s", diff)
			}
			// Tool-policy frames from the tunnel reach the server.
			tun.OnFrame(context.Background(), &agentv1.Frame{Body: &agentv1.Frame_ToolPolicy{ToolPolicy: &agentv1.ToolPolicy{Version: 1, DisabledTools: tc.want}}})
			if got := srv.Exposed(); len(got) != 0 {
				t.Errorf("tools after disabling all: %v", got)
			}
			// Replies can't go out without a tunnel; session ends are wired.
			if tun.OnSessionEnd == nil {
				t.Error("OnSessionEnd not wired")
			}
			tun.OnSessionEnd()
		})
	}
}
