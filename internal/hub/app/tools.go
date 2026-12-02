package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/agentmcp"
	"github.com/garymackenzie/blueprint/internal/hub/server"
	"github.com/garymackenzie/blueprint/internal/hub/store"
)

// agentTools is the MCP client the tool API needs (agentmcp.Client).
type agentTools interface {
	Tools(ctx context.Context, id *agentv1.Identity) ([]*mcp.Tool, error)
	Call(ctx context.Context, id *agentv1.Identity, tool string, args map[string]any, timeout time.Duration) (*mcp.CallToolResult, error)
}

// toolCaller adapts the agent MCP client to the API (server.ToolCaller).
type toolCaller struct{ client agentTools }

func toolError(err error) error {
	switch {
	case errors.Is(err, agentmcp.ErrAgentOffline):
		return fmt.Errorf("%w: %w", server.ErrAgentOffline, err)
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%w: %w", server.ErrToolTimeout, err)
	}
	return err
}

// Tools implements server.ToolCaller.
func (t toolCaller) Tools(ctx context.Context, id *agentv1.Identity) ([]server.ToolInfo, error) {
	tools, err := t.client.Tools(ctx, id)
	if err != nil {
		return nil, toolError(err)
	}
	out := make([]server.ToolInfo, 0, len(tools))
	for _, tl := range tools {
		info := server.ToolInfo{Name: tl.Name, Title: tl.Title, Description: tl.Description, InputSchema: tl.InputSchema}
		if a := tl.Annotations; a != nil {
			info.ReadOnly = a.ReadOnlyHint
			if info.Title == "" {
				info.Title = a.Title
			}
		}
		out = append(out, info)
	}
	return out, nil
}

// Call implements server.ToolCaller.
func (t toolCaller) Call(ctx context.Context, id *agentv1.Identity, tool string, args map[string]any, timeout time.Duration) (server.ToolResult, error) {
	res, err := t.client.Call(ctx, id, tool, args, timeout)
	var rpcErr *jsonrpc.Error
	if errors.As(err, &rpcErr) {
		// The agent answered with a protocol error (unknown or disabled tool,
		// arguments that don't fit its schema): the tool's error, not a
		// transport failure.
		return server.ToolResult{IsError: true, Text: rpcErr.Message}, nil
	}
	if err != nil {
		return server.ToolResult{}, toolError(err)
	}
	out := server.ToolResult{IsError: res.IsError, Result: res.StructuredContent}
	var text []string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text = append(text, tc.Text)
		}
	}
	out.Text = strings.Join(text, "\n")
	if res.StructuredContent != nil {
		if data, err := json.Marshal(res.StructuredContent); err == nil {
			out.Bytes = len(data)
		}
	}
	return out, nil
}

// toolAudit stores audited calls (server.ToolAudit).
type toolAudit struct{ calls *store.ToolCalls }

// Record implements server.ToolAudit.
func (a toolAudit) Record(ctx context.Context, rec server.ToolCallRecord) error {
	return a.calls.Record(ctx, store.ToolCall{
		At: rec.At, Fleet: rec.Agent.GetFleet(), Site: rec.Agent.GetSite(), Cluster: rec.Agent.GetCluster(), Node: rec.Agent.GetNode(),
		Tool: rec.Tool, Arguments: rec.Arguments, Caller: rec.Caller, TokenID: rec.TokenID,
		Outcome: rec.Outcome, Error: rec.Error, Duration: rec.Duration, ResultBytes: rec.ResultBytes,
	})
}

// List implements server.ToolAudit.
func (a toolAudit) List(ctx context.Context, q server.ToolCallQuery) ([]server.ToolCallView, error) {
	calls, err := a.calls.List(ctx, store.ToolCallQuery{Fleets: q.Fleets, Fleet: q.Fleet, Site: q.Site, BeforeID: q.BeforeID, Limit: q.Limit})
	if err != nil {
		return nil, err
	}
	out := make([]server.ToolCallView, 0, len(calls))
	for _, c := range calls {
		out = append(out, server.ToolCallView{
			ID: c.ID, At: c.At, Fleet: c.Fleet, Site: c.Site, Cluster: c.Cluster, Node: c.Node, Tool: c.Tool,
			Arguments: c.Arguments, Caller: c.Caller, Outcome: c.Outcome, Error: c.Error,
			DurationMS: c.Duration.Milliseconds(), ResultBytes: c.ResultBytes,
		})
	}
	return out, nil
}
