package app

import (
	"context"
	"log/slog"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/config"
	"github.com/garymackenzie/blueprint/internal/agent/observe"
	"github.com/garymackenzie/blueprint/internal/agent/observe/k8s"
	"github.com/garymackenzie/blueprint/internal/agent/tools"
	"github.com/garymackenzie/blueprint/internal/agent/tunnel"
	"github.com/garymackenzie/blueprint/internal/version"
)

// modeTools are the MCP tools for the agent's mode (ADR-0016), answering
// from its observed state and, for events, the cluster (nil: no events
// tool).
func modeTools(mode agentv1.AgentMode, state tools.Source, events tools.EventLister) []tools.Tool {
	switch mode {
	case agentv1.AgentMode_AGENT_MODE_CLUSTER:
		ts := []tools.Tool{tools.ClusterInfoTool(state, version.Get().Version), tools.ResourcesTool(state)}
		if events != nil {
			ts = append(ts, tools.EventsTool(events))
		}
		return ts
	case agentv1.AgentMode_AGENT_MODE_NODE:
		return []tools.Tool{tools.NodeInventoryTool(state)}
	case agentv1.AgentMode_AGENT_MODE_UNSPECIFIED:
	}
	return nil
}

// toolServer returns the agent's MCP server and connects it to the tunnel:
// MCP and tool-policy frames go to it, its replies go out without queueing
// behind a snapshot, and its sessions end with each tunnel session.
// watcher, if any, is the cluster watch, whose client lists events.
func toolServer(cfg config.Config, state *observe.State, watcher *k8s.Watcher, tun *tunnel.Client, log *slog.Logger) (*tools.Server, error) {
	var events tools.EventLister
	if watcher != nil {
		events = clusterEvents{dyn: watcher.Dynamic}
	}
	srv, err := tools.New(tools.Config{
		Tools:           modeTools(cfg.Mode, state, events),
		NeverAllowWrite: cfg.MCPNeverAllowWrite,
		Version:         version.Get().Version,
		Log:             log,
		Send: func(ctx context.Context, m *agentv1.McpMessage) error {
			return tun.SendNow(ctx, &agentv1.Frame{Body: &agentv1.Frame_Mcp{Mcp: m}})
		},
	})
	if err != nil {
		return nil, err
	}
	tun.OnFrame = func(ctx context.Context, f *agentv1.Frame) { srv.HandleFrame(ctx, f) }
	tun.OnSessionEnd = srv.Reset
	tun.Capabilities = srv.Capabilities()
	if cfg.MCPNeverAllowWrite {
		log.Info("read-write MCP tools are locked off on this site (BP_MCP_NEVER_ALLOW_WRITE)")
	}
	return srv, nil
}
