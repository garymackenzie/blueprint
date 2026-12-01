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

// clusterReaders read live from Kubernetes for the cluster tools; nil
// fields leave their tools out.
type clusterReaders struct {
	events tools.EventLister
	logs   tools.LogReader
}

// modeTools are the MCP tools for the agent's mode (ADR-0016), answering
// from its observed state and, for events and logs, the cluster.
func modeTools(mode agentv1.AgentMode, state tools.Source, cluster clusterReaders) []tools.Tool {
	switch mode {
	case agentv1.AgentMode_AGENT_MODE_CLUSTER:
		ts := []tools.Tool{tools.ClusterInfoTool(state, version.Get().Version), tools.ResourcesTool(state)}
		if cluster.events != nil {
			ts = append(ts, tools.EventsTool(cluster.events))
		}
		if cluster.logs != nil {
			ts = append(ts, tools.LogsTool(cluster.logs))
		}
		return ts
	case agentv1.AgentMode_AGENT_MODE_NODE:
		return []tools.Tool{tools.NodeInventoryTool(state)}
	case agentv1.AgentMode_AGENT_MODE_UNSPECIFIED:
	}
	return nil
}

// readersFor returns the cluster readers built on the watch's clients.
func readersFor(watcher *k8s.Watcher) clusterReaders {
	var r clusterReaders
	if watcher == nil {
		return r
	}
	if watcher.Dynamic != nil {
		r.events = clusterEvents{dyn: watcher.Dynamic}
	}
	if d, ok := watcher.Discovery.(*httpDiscovery); ok {
		r.logs = clusterLogs{base: d.base, client: d.client}
	}
	return r
}

// toolServer returns the agent's MCP server and connects it to the tunnel:
// MCP and tool-policy frames go to it, its replies go out without queueing
// behind a snapshot, and its sessions end with each tunnel session.
// watcher, if any, is the cluster watch, whose clients read events and logs.
func toolServer(cfg config.Config, state *observe.State, watcher *k8s.Watcher, tun *tunnel.Client, log *slog.Logger) (*tools.Server, error) {
	srv, err := tools.New(tools.Config{
		Tools:           modeTools(cfg.Mode, state, readersFor(watcher)),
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
