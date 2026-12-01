package app

import (
	"context"
	"log/slog"
	"testing"

	"github.com/google/go-cmp/cmp"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/rest"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/config"
	"github.com/garymackenzie/blueprint/internal/agent/observe"
	"github.com/garymackenzie/blueprint/internal/agent/observe/k8s"
	"github.com/garymackenzie/blueprint/internal/agent/tools"
	"github.com/garymackenzie/blueprint/internal/agent/tunnel"
)

func TestToolServerPerMode(t *testing.T) {
	t.Parallel()
	disc, err := newHTTPDiscovery(&rest.Config{Host: "https://127.0.0.1:1"})
	if err != nil {
		t.Fatal(err)
	}
	watcher := &k8s.Watcher{Discovery: disc, Dynamic: dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{eventsGVR: "EventList"})}
	tests := []struct {
		name       string
		mode       agentv1.AgentMode
		watcher    *k8s.Watcher
		neverWrite bool
		want       []string
		wantCaps   []string
	}{
		{"cluster", agentv1.AgentMode_AGENT_MODE_CLUSTER, watcher, false, []string{"get_cluster_info", "get_events", "get_logs", "get_resources"}, []string{tools.CapabilityMCP}},
		{"cluster without a watch", agentv1.AgentMode_AGENT_MODE_CLUSTER, nil, false, []string{"get_cluster_info", "get_resources"}, []string{tools.CapabilityMCP}},
		{"node", agentv1.AgentMode_AGENT_MODE_NODE, nil, true, []string{"get_node_inventory"}, []string{tools.CapabilityMCP, tools.CapabilityWriteLocked}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tun := &tunnel.Client{}
			srv, err := toolServer(config.Config{Mode: tc.mode, MCPNeverAllowWrite: tc.neverWrite}, observe.NewState(), tc.watcher, tun, slog.New(slog.DiscardHandler))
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
