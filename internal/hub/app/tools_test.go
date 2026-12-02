package app

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/agentmcp"
	"github.com/garymackenzie/blueprint/internal/hub/server"
)

type fakeAgentTools struct {
	tools []*mcp.Tool
	res   *mcp.CallToolResult
	err   error
}

func (f fakeAgentTools) Tools(context.Context, *agentv1.Identity) ([]*mcp.Tool, error) {
	return f.tools, f.err
}

func (f fakeAgentTools) Call(context.Context, *agentv1.Identity, string, map[string]any, time.Duration) (*mcp.CallToolResult, error) {
	return f.res, f.err
}

func TestToolCallerAdapter(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id := &agentv1.Identity{Fleet: "retail", Site: "lyon", Cluster: "edge"}
	tc := toolCaller{client: fakeAgentTools{
		tools: []*mcp.Tool{
			{Name: "get_logs", Description: "logs", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, Title: "Pod logs"}},
			{Name: "plain", Title: "Plain"},
		},
		res: &mcp.CallToolResult{
			StructuredContent: map[string]any{"lines": []any{"a"}},
			Content:           []mcp.Content{&mcp.TextContent{Text: "1 line"}, &mcp.TextContent{Text: "more"}},
		},
	}}
	tools, err := tc.Tools(ctx, id)
	if err != nil || len(tools) != 2 || !tools[0].ReadOnly || tools[0].Title != "Pod logs" || tools[1].ReadOnly || tools[1].Title != "Plain" {
		t.Fatalf("tools = %+v %v", tools, err)
	}
	res, err := tc.Call(ctx, id, "get_logs", nil, time.Second)
	if err != nil || res.Text != "1 line\nmore" || res.Bytes != len(`{"lines":["a"]}`) || res.IsError {
		t.Fatalf("result = %+v %v", res, err)
	}

	for _, tcase := range []struct {
		err  error
		want error
	}{
		{fmt.Errorf("x: %w", agentmcp.ErrAgentOffline), server.ErrAgentOffline},
		{context.DeadlineExceeded, server.ErrToolTimeout},
	} {
		bad := toolCaller{client: fakeAgentTools{err: tcase.err}}
		if _, err = bad.Call(ctx, id, "x", nil, time.Second); !errors.Is(err, tcase.want) {
			t.Errorf("Call error %v, want %v", err, tcase.want)
		}
		if _, err = bad.Tools(ctx, id); !errors.Is(err, tcase.want) {
			t.Errorf("Tools error %v, want %v", err, tcase.want)
		}
	}
	rpc := toolCaller{client: fakeAgentTools{err: fmt.Errorf("calling: %w", &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: `unknown tool "get_logs"`})}}
	if res, err = rpc.Call(ctx, id, "get_logs", nil, time.Second); err != nil || !res.IsError || res.Text != `unknown tool "get_logs"` {
		t.Fatalf("protocol error = %+v %v", res, err)
	}
	other := errors.New("boom")
	if _, err = (toolCaller{client: fakeAgentTools{err: other}}).Call(ctx, id, "x", nil, time.Second); !errors.Is(err, other) {
		t.Fatalf("other error: %v", err)
	}
}
