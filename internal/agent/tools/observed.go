package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/observe"
)

// Tools answering from the agent's observed state (the same, already
// redacted data the agent reports to the hub, as it is right now).

// summary is a tool result's text content: one line describing the
// structured content, which carries the data. (The SDK would otherwise
// repeat the whole result as text, doubling its size on the wire.)
func summary(format string, args ...any) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf(format, args...)}}}
}

// ClusterInfo is get_cluster_info's result.
type ClusterInfo struct {
	AgentVersion string `json:"agentVersion"`
	// Kubernetes is the cluster summary: versions, distributions, nodes.
	Kubernetes any `json:"kubernetes,omitempty"`
	// CNI lists the detected CNIs with version and health.
	CNI []any `json:"cni"`
	// Counts is how many resources of each kind the agent observes.
	Counts map[string]int `json:"counts"`
}

// ClusterInfoTool is get_cluster_info, for the cluster agent.
func ClusterInfoTool(src Source, version string) Tool {
	return Tool{Name: "get_cluster_info", Class: ReadOnly, Add: func(s *mcp.Server) {
		mcp.AddTool(s, &mcp.Tool{
			Name:        "get_cluster_info",
			Title:       "Cluster info",
			Description: "Summary of the Kubernetes cluster this agent observes: Kubernetes versions and distribution, node readiness, the CNI and its health, and how many resources of each kind exist. Read-only; answers from the agent's live watch.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: ptr(false)},
		}, func(_ context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, ClusterInfo, error) {
			info := ClusterInfo{AgentVersion: version, CNI: []any{}, Counts: map[string]int{}}
			for _, r := range src.Resources(nil) {
				k := r.GetKey()
				if k.GetApiVersion() != observe.SummaryAPIVersion {
					info.Counts[k.GetKind()]++
					continue
				}
				var body any
				if json.Unmarshal(r.GetJson(), &body) != nil {
					continue
				}
				switch k.GetKind() {
				case "Cluster":
					info.Kubernetes = body
				case "CNI":
					info.CNI = append(info.CNI, body)
				}
			}
			return summary("cluster summary, %d CNI(s), %d resource kinds", len(info.CNI), len(info.Counts)), info, nil
		})
	}}
}

// NodeInventoryInput is get_node_inventory's input.
type NodeInventoryInput struct {
	Kind   string `json:"kind,omitempty" jsonschema:"only resources of this kind: OSRelease, Kernel, Package, Snapshot, Sysctl, SystemdUnit, ManagedFile, KubernetesDistribution, ContainerRuntime, FirmwareStatus, FirmwareComponent or BIOSSettings"`
	Name   string `json:"name,omitempty" jsonschema:"only resources whose name contains this text (case-insensitive)"`
	Cursor string `json:"cursor,omitempty" jsonschema:"nextCursor from the previous page"`
	Limit  int    `json:"limit,omitempty" jsonschema:"items per page, default 200, at most 1000"`
}

// NodeInventoryTool is get_node_inventory, for the node agent.
func NodeInventoryTool(src Source) Tool {
	return Tool{Name: "get_node_inventory", Class: ReadOnly, Add: func(s *mcp.Server) {
		mcp.AddTool(s, &mcp.Tool{
			Name:  "get_node_inventory",
			Title: "Node inventory",
			Description: "The host's inventory as the node agent last collected it: OS release and pending reboot, kernel, packages, snapshots, sysctls, systemd units, managed files (by fingerprint) and Kubernetes distribution config; " +
				"and, on servers with a BMC, firmware: FirmwareStatus (whether it could be read, and why not), FirmwareComponent (each installed firmware version) and BIOSSettings (Secure Boot, virtualisation, power profile, pending changes). " +
				"Secrets are never included. Paged: pass nextCursor back to continue. Read-only.",
			Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: ptr(false)},
		}, func(_ context.Context, _ *mcp.CallToolRequest, in NodeInventoryInput) (*mcp.CallToolResult, Page, error) {
			name := strings.ToLower(in.Name)
			rs := src.Resources(func(k *agentv1.ResourceKey) bool {
				return (in.Kind == "" || strings.EqualFold(k.GetKind(), in.Kind)) &&
					(name == "" || strings.Contains(strings.ToLower(k.GetName()), name))
			})
			p, err := page(rs, in.Cursor, in.Limit)
			if err != nil {
				return nil, Page{}, err
			}
			return summary("%d of %d inventory items", len(p.Items), p.Total), p, nil
		})
	}}
}

func ptr[T any](v T) *T { return &v }
