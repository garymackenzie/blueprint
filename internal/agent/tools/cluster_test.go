package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/observe"
	"github.com/garymackenzie/blueprint/internal/protocol/mcptunnel"
)

func pod(ns, name string, labels map[string]string) *agentv1.Resource {
	return res(agentv1.Layer_LAYER_WORKLOADS, "v1", "Pod", ns, name, map[string]any{
		"metadata": map[string]any{"name": name, "namespace": ns, "labels": labels},
	})
}

func callTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any, out any) *mcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError && out != nil {
		decode(t, res, out)
	}
	return res
}

func TestResources(t *testing.T) {
	t.Parallel()
	st := stateWith(
		pod("shop", "web-1", map[string]string{"app": "web", "tier": "front"}),
		pod("shop", "web-2", map[string]string{"app": "web"}),
		pod("shop", "db-0", map[string]string{"app": "db"}),
		pod("kube-system", "coredns", map[string]string{"k8s-app": "kube-dns"}),
		res(agentv1.Layer_LAYER_KUBERNETES, "v1", "Node", "", "n1", map[string]any{}),
	)
	h := newHub(t, Config{Tools: []Tool{ResourcesTool(st)}})
	cs, _ := h.connect()
	names := func(p Page) []string {
		var out []string
		for _, it := range p.Items {
			out = append(out, it.Namespace+"/"+it.Name)
		}
		return out
	}
	tests := []struct {
		args map[string]any
		want []string
	}{
		{map[string]any{"kind": "pod"}, []string{"kube-system/coredns", "shop/db-0", "shop/web-1", "shop/web-2"}},
		{map[string]any{"kind": "Pod", "namespace": "shop", "name": "WEB"}, []string{"shop/web-1", "shop/web-2"}},
		{map[string]any{"kind": "Pod", "labels": "app=web, tier=front"}, []string{"shop/web-1"}},
		{map[string]any{"kind": "Node"}, []string{"/n1"}},
		{map[string]any{"kind": "Deployment"}, nil},
	}
	for _, tc := range tests {
		var p Page
		callTool(t, cs, "get_resources", tc.args, &p)
		if diff := cmp.Diff(tc.want, names(p)); diff != "" {
			t.Errorf("%v (-want +got):\n%s", tc.args, diff)
		}
	}
	for _, bad := range []map[string]any{{}, {"kind": "Pod", "labels": "app!=web"}, {"kind": "Pod", "labels": "noequals"}} {
		if res := callTool(t, cs, "get_resources", bad, nil); !res.IsError {
			t.Errorf("%v was accepted", bad)
		}
	}
}

// fakeEvents records the query and visits canned events.
type fakeEvents struct {
	ns, selector string
	max          int
	events       []map[string]any
	incomplete   bool
	err          error
}

func (f *fakeEvents) ListEvents(_ context.Context, ns, selector string, maxEvents int, visit func(map[string]any)) (bool, error) {
	f.ns, f.selector, f.max = ns, selector, maxEvents
	if f.err != nil {
		return false, f.err
	}
	for _, e := range f.events {
		visit(e)
	}
	return !f.incomplete, nil
}

func ev(reason, last string, extra map[string]any) map[string]any {
	e := map[string]any{
		"type": "Warning", "reason": reason, "message": reason + " happened",
		"involvedObject": map[string]any{"kind": "Pod", "namespace": "shop", "name": "web-1"},
		"lastTimestamp":  last, "firstTimestamp": "2026-12-01T10:00:00Z", "count": int64(3),
		"source": map[string]any{"component": "kubelet"},
	}
	for k, v := range extra {
		e[k] = v
	}
	return e
}

func TestEvents(t *testing.T) {
	t.Parallel()
	fe := &fakeEvents{events: []map[string]any{
		ev("Old", "2026-12-01T10:05:00Z", nil),
		ev("Newest", "2026-12-01T12:00:00Z", map[string]any{"message": "pull failed: password=hunter2"}),
		ev("Middle", "2026-12-01T11:00:00Z", nil),
		// events.k8s.io style: eventTime and series, no lastTimestamp or count.
		ev("Series", "", map[string]any{
			"lastTimestamp": nil, "firstTimestamp": nil, "count": nil, "source": nil, "reportingComponent": "scheduler",
			"eventTime": "2026-12-01T10:30:00.123456Z",
			"series":    map[string]any{"count": float64(9), "lastObservedTime": "2026-12-01T11:30:00Z"},
		}),
		ev("Long", "2026-12-01T09:00:00Z", map[string]any{"message": strings.Repeat("é", maxEventLength)}),
	}}
	h := newHub(t, Config{Tools: []Tool{EventsTool(fe)}})
	cs, _ := h.connect()

	var out Events
	callTool(t, cs, "get_events", map[string]any{"namespace": "shop", "kind": "Pod", "name": "web-1", "type": "Warning", "limit": 3}, &out)
	if fe.ns != "shop" || fe.selector != "involvedObject.kind=Pod,involvedObject.name=web-1,type=Warning" || fe.max != scanEvents {
		t.Fatalf("query: ns %q selector %q max %d", fe.ns, fe.selector, fe.max)
	}
	var reasons []string
	for _, e := range out.Events {
		reasons = append(reasons, e.Reason)
	}
	if diff := cmp.Diff([]string{"Newest", "Series", "Middle"}, reasons); diff != "" {
		t.Fatalf("most recent first (-want +got):\n%s", diff)
	}
	if out.Matched != 5 {
		t.Fatalf("matched = %d", out.Matched)
	}
	first := out.Events[0]
	if first.Message != "pull failed: password="+observe.Redacted || first.Object != "Pod shop/web-1" || first.Count != 3 || first.Source != "kubelet" {
		t.Fatalf("event = %+v", first)
	}
	if s := out.Events[1]; s.Count != 9 || s.Source != "scheduler" || s.First.Format(time.RFC3339) != "2026-12-01T10:30:00Z" || s.Last.Format(time.RFC3339) != "2026-12-01T11:30:00Z" {
		t.Fatalf("series event = %+v", s)
	}
	if out.Incomplete {
		t.Fatal("complete scan reported incomplete")
	}

	callTool(t, cs, "get_events", nil, &out)
	if fe.ns != "" || fe.selector != "" || len(out.Events) != 5 {
		t.Fatalf("no filters: ns %q selector %q, %d events", fe.ns, fe.selector, len(out.Events))
	}
	for _, e := range out.Events {
		if e.Reason == "Long" && (len(e.Message) > maxEventLength+4 || !strings.HasSuffix(e.Message, "…")) {
			t.Fatalf("long message not truncated cleanly: %d bytes", len(e.Message))
		}
	}

	fe.incomplete = true
	callTool(t, cs, "get_events", nil, &out)
	if !out.Incomplete {
		t.Fatal("a capped scan wasn't reported")
	}
	fe.incomplete = false

	for _, bad := range []map[string]any{
		{"name": "web-1,type=Normal"},
		{"kind": "Pod=x"},
		{"namespace": "a b"},
		{"type": "Fatal"},
		{"namespace": ".."},
		{"namespace": "a/b"},
		{"name": "Web"},
		{"kind": "Pod/x"},
	} {
		if res := callTool(t, cs, "get_events", bad, nil); !res.IsError {
			t.Errorf("%v was accepted", bad)
		}
	}
	fe.err = errors.New("forbidden")
	if res := callTool(t, cs, "get_events", nil, nil); !res.IsError {
		t.Error("a list error was not a tool error")
	}
}

func TestRecentEventsBudget(t *testing.T) {
	t.Parallel()
	r := newRecentEvents(maxEvents)
	for i := range maxEvents {
		e := ev("Big", time.Date(2026, 12, 1, 0, 0, i, 0, time.UTC).Format(time.RFC3339), map[string]any{"message": strings.Repeat("<", maxEventLength)})
		r.add(e)
	}
	out := r.result()
	if !out.Incomplete || len(out.Events) == 0 || len(out.Events) >= maxEvents {
		t.Fatalf("budget: %d events, incomplete %v", len(out.Events), out.Incomplete)
	}
	data, _ := json.Marshal(out)
	if len(data) > mcptunnel.ResultBudget {
		t.Fatalf("result is %d bytes", len(data))
	}
	// The most recent are kept.
	if want := time.Date(2026, 12, 1, 0, 0, maxEvents-1, 0, time.UTC); !out.Events[0].Last.Equal(want) {
		t.Fatalf("first kept = %v", out.Events[0].Last)
	}
}
