package tools

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/observe"
	"github.com/garymackenzie/blueprint/internal/protocol/mcptunnel"
)

func res(layer agentv1.Layer, apiVersion, kind, ns, name string, body any) *agentv1.Resource {
	data, _ := json.Marshal(body)
	return &agentv1.Resource{
		Key:             &agentv1.ResourceKey{Layer: layer, ApiVersion: apiVersion, Kind: kind, Namespace: ns, Name: name},
		ResourceVersion: "1", Json: data,
	}
}

func stateWith(rs ...*agentv1.Resource) *observe.State {
	st := observe.NewState()
	for _, r := range rs {
		st.Upsert(r)
	}
	return st
}

func TestClusterInfo(t *testing.T) {
	t.Parallel()
	k8s, cni := agentv1.Layer_LAYER_KUBERNETES, agentv1.Layer_LAYER_CNI_CSI
	st := stateWith(
		res(k8s, observe.SummaryAPIVersion, "Cluster", "", "cluster", map[string]any{"nodes": 3, "readyNodes": 3}),
		res(cni, observe.SummaryAPIVersion, "CNI", "", "flannel", map[string]any{"type": "flannel", "healthy": true}),
		res(k8s, "v1", "Node", "", "n1", map[string]any{}),
		res(k8s, "v1", "Node", "", "n2", map[string]any{}),
		res(agentv1.Layer_LAYER_WORKLOADS, "v1", "Pod", "default", "web", map[string]any{}),
	)
	h := newHub(t, Config{Tools: []Tool{ClusterInfoTool(st, "v1.2.3")}})
	cs, _ := h.connect()
	out, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "get_cluster_info"})
	if err != nil {
		t.Fatal(err)
	}
	var got ClusterInfo
	decode(t, out, &got)
	want := ClusterInfo{
		AgentVersion: "v1.2.3",
		Kubernetes:   map[string]any{"nodes": float64(3), "readyNodes": float64(3)},
		CNI:          []any{map[string]any{"type": "flannel", "healthy": true}},
		Counts:       map[string]int{"Node": 2, "Pod": 1},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("cluster info (-want +got):\n%s", diff)
	}
	// The text content is a one-line summary, not a second copy of the data.
	if text := out.Content[0].(*mcp.TextContent).Text; strings.Contains(text, "{") {
		t.Errorf("text content repeats the data: %q", text)
	}
}

func inventory(n int) *observe.State {
	osl := agentv1.Layer_LAYER_OS
	rs := []*agentv1.Resource{
		res(osl, "node.blueprint.dev/v1alpha1", "OSRelease", "", "os", map[string]any{"release": "SL Micro 6.1"}),
		res(osl, "node.blueprint.dev/v1alpha1", "Kernel", "", "kernel", map[string]any{"release": "6.4"}),
	}
	for i := range n {
		rs = append(rs, res(osl, "node.blueprint.dev/v1alpha1", "Package", "", fmt.Sprintf("pkg-%04d", i), map[string]any{"version": "1"}))
	}
	return stateWith(rs...)
}

func callInventory(t *testing.T, cs *mcp.ClientSession, args map[string]any) (Page, *mcp.CallToolResult) {
	t.Helper()
	out, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "get_node_inventory", Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	var p Page
	if !out.IsError {
		decode(t, out, &p)
	}
	return p, out
}

func TestNodeInventoryFiltersAndPages(t *testing.T) {
	t.Parallel()
	h := newHub(t, Config{Tools: []Tool{NodeInventoryTool(inventory(450))}})
	cs, _ := h.connect()

	p, _ := callInventory(t, cs, map[string]any{"kind": "osrelease"})
	if p.Total != 1 || len(p.Items) != 1 || p.Items[0].Name != "os" || p.NextCursor != "" {
		t.Fatalf("kind filter: %+v", p)
	}
	if body, _ := p.Items[0].Body.(map[string]any); body["release"] != "SL Micro 6.1" {
		t.Fatalf("body = %v", p.Items[0].Body)
	}

	p, _ = callInventory(t, cs, map[string]any{"name": "PKG-000"})
	if p.Total != 10 {
		t.Fatalf("name filter matched %d, want 10", p.Total)
	}

	// Walk every package in pages of 200.
	var names []string
	cursor := ""
	for pages := 0; ; pages++ {
		if pages > 5 {
			t.Fatal("paging did not end")
		}
		p, _ = callInventory(t, cs, map[string]any{"kind": "Package", "cursor": cursor})
		if p.Total != 450 {
			t.Fatalf("total = %d", p.Total)
		}
		for _, it := range p.Items {
			names = append(names, it.Name)
		}
		if p.NextCursor == "" {
			break
		}
		cursor = p.NextCursor
	}
	if len(names) != 450 || names[0] != "pkg-0000" || names[449] != "pkg-0449" {
		t.Fatalf("paged %d names, first %q last %q", len(names), names[0], names[len(names)-1])
	}

	_, out := callInventory(t, cs, map[string]any{"cursor": "not-a-cursor"})
	if !out.IsError {
		t.Fatal("a bad cursor was accepted")
	}
}

func TestPageLimitsAndBudget(t *testing.T) {
	t.Parallel()
	rs := inventory(50).Resources(nil)
	p, err := page(rs, "", 5000)
	if err != nil || len(p.Items) != 52 {
		t.Fatalf("limit is capped at MaxLimit, not below the data: %d items, %v", len(p.Items), err)
	}
	p, err = page(rs, "", 10)
	if err != nil || len(p.Items) != 10 || p.NextCursor == "" {
		t.Fatalf("limit 10: %d items, cursor %q, %v", len(p.Items), p.NextCursor, err)
	}

	// Large bodies: a page stops at the byte budget; one bigger than the
	// budget is listed without its body.
	big := strings.Repeat("x", mcptunnel.ResultBudget/3)
	huge := strings.Repeat("y", mcptunnel.ResultBudget+1)
	osl := agentv1.Layer_LAYER_OS
	rs = stateWith(
		res(osl, "", "File", "", "a", big), res(osl, "", "File", "", "b", big),
		res(osl, "", "File", "", "c", big), res(osl, "", "File", "", "d", huge),
	).Resources(nil)
	p, err = page(rs, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Items) != 2 || p.NextCursor == "" {
		t.Fatalf("first page: %d items, cursor %q", len(p.Items), p.NextCursor)
	}
	p, err = page(rs, p.NextCursor, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Items) != 2 || p.Items[0].Name != "c" || p.Items[1].Name != "d" || !p.Items[1].Truncated || p.Items[1].Body != nil {
		t.Fatalf("second page: %+v", p.Items)
	}
	data, _ := json.Marshal(p)
	if len(data) > mcptunnel.ResultBudget+16<<10 {
		t.Fatalf("page is %d bytes", len(data))
	}
}

func TestCursorRoundTrip(t *testing.T) {
	t.Parallel()
	k := &agentv1.ResourceKey{Layer: agentv1.Layer_LAYER_WORKLOADS, Kind: "Pod", ApiVersion: "v1", Namespace: "ns", Name: "n"}
	got, err := decodeCursor(encodeCursor(k))
	if err != nil {
		t.Fatal(err)
	}
	if got.String() != k.String() {
		t.Fatalf("cursor round trip: %v != %v", got, k)
	}
	for _, bad := range []string{"!!", "e30"} { // not base64; {} with no kind
		if _, err = decodeCursor(bad); err == nil {
			t.Errorf("decodeCursor(%q) succeeded", bad)
		}
	}
}

// decode turns a tool's structured content into v.
func decode(t *testing.T, res *mcp.CallToolResult, v any) {
	t.Helper()
	if res.IsError {
		t.Fatalf("tool error: %+v", res.Content)
	}
	data, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(data, v); err != nil {
		t.Fatal(err)
	}
}
