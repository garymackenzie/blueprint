//go:build integration

package store

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/invariants"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

func resource(layer agentv1.Layer, apiVersion, kind, ns, name, body string) *agentv1.Resource {
	return &agentv1.Resource{
		Key:             &agentv1.ResourceKey{Layer: layer, ApiVersion: apiVersion, Kind: kind, Namespace: ns, Name: name},
		ResourceVersion: "1", Json: []byte(body),
	}
}

func TestTargetView(t *testing.T) {
	o, clk := migratedObserved(t)
	ctx := context.Background()
	clusterM := agentv1.AgentMode_AGENT_MODE_CLUSTER
	var (
		edge      = &agentv1.Identity{Fleet: "retail", Site: "store-1", Cluster: "edge"}
		pos1      = &agentv1.Identity{Fleet: "retail", Site: "store-1", Cluster: "edge", Node: "pos-1"}
		pos2      = &agentv1.Identity{Fleet: "retail", Site: "store-1", Cluster: "edge", Node: "pos-2"}
		loose     = &agentv1.Identity{Fleet: "retail", Site: "store-1", Node: "pos-9"}
		elsewhere = &agentv1.Identity{Fleet: "retail", Site: "store-2", Cluster: "edge"}
	)
	privileged := resource(agentv1.Layer_LAYER_WORKLOADS, "v1", "Pod", "pos", "api",
		`{"metadata":{"name":"api","namespace":"pos"},"spec":{"containers":[{"name":"app","securityContext":{"privileged":true}}]}}`)
	osRel := resource(agentv1.Layer_LAYER_OS, "node.blueprint.dev/v1alpha1", "OSRelease", "", "os", `{"release":{"id":"sles","versionId":"16.0"}}`)
	for _, s := range []struct {
		id   *agentv1.Identity
		mode agentv1.AgentMode
		rs   []*agentv1.Resource
	}{
		{edge, clusterM, []*agentv1.Resource{privileged}},
		{pos1, nodeM, []*agentv1.Resource{osRel}},
		{loose, nodeM, []*agentv1.Resource{osRel}},
		{elsewhere, clusterM, []*agentv1.Resource{privileged}},
	} {
		if r := must(o.AddSnapshotChunk(ctx, s.id, s.mode, snapshot("s1", 1, 10, s.rs...)[0])); r != SnapshotApplied {
			t.Fatalf("snapshot for %s: %v", AgentKey(s.id), r)
		}
	}
	clk.add(10 * time.Minute)
	must(o.Heartbeat(ctx, pos2, nodeM, &agentv1.Heartbeat{})) // seen, but no snapshot yet

	v, err := o.TargetView(ctx, "retail", "store-1", "edge", 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	wantAgents := []invariants.Agent{
		{ID: "retail/store-1/edge/", Mode: invariants.ModeCluster, Synced: true, Stale: true},
		{ID: "retail/store-1/edge/pos-1", Mode: invariants.ModeNode, Synced: true, Stale: true},
		{ID: "retail/store-1/edge/pos-2", Mode: invariants.ModeNode},
	}
	if diff := cmp.Diff(wantAgents, v.Agents()); diff != "" {
		t.Errorf("agents (-want +got):\n%s", diff)
	}
	pods := v.Objects("v1", "Pod")
	if len(pods) != 1 || pods[0].Agent != "retail/store-1/edge/" || pods[0].Namespace != "pos" || pods[0].Name != "api" {
		t.Fatalf("pods = %+v", pods)
	}
	var body map[string]any
	if jsonErr := json.Unmarshal(pods[0].Body, &body); jsonErr != nil || body["spec"] == nil {
		t.Errorf("pod body %s: %v", pods[0].Body, jsonErr)
	}
	if got := v.Objects("node.blueprint.dev/v1alpha1", "OSRelease"); len(got) != 1 || got[0].Agent != "retail/store-1/edge/pos-1" {
		t.Errorf("OS releases = %+v", got)
	}

	// The engine runs on the view: the privileged pod fails, from a stale agent.
	eff := &desired.Effective{
		Fleet: "retail", Site: "store-1", Cluster: "edge",
		Spec: desired.Spec{Invariants: map[string]*desired.Invariant{"no-privileged-pods": {}}},
	}
	r, err := invariants.Evaluate(ctx, invariants.Builtin(), eff, v)
	if err != nil {
		t.Fatal(err)
	}
	if res := r.Results[0]; res.Status != invariants.StatusFail || !res.Stale || len(res.Evidence) != 1 ||
		res.Evidence[0].Path != "spec.containers[app].securityContext.privileged" {
		t.Errorf("result = %+v", res)
	}

	// A site's nodes outside any cluster are their own target; fresh data isn't stale.
	v, err = o.TargetView(ctx, "retail", "store-1", "", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]invariants.Agent{{ID: "retail/store-1//pos-9", Mode: invariants.ModeNode, Synced: true}}, v.Agents()); diff != "" {
		t.Errorf("site agents (-want +got):\n%s", diff)
	}

	// An unknown target is empty, not an error.
	v, err = o.TargetView(ctx, "retail", "store-9", "edge", time.Hour)
	if err != nil || len(v.Agents()) != 0 || len(v.Objects("v1", "Pod")) != 0 {
		t.Errorf("unknown target: %v, %+v", err, v)
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, cancelErr := o.TargetView(cancelled, "retail", "store-1", "edge", time.Hour); cancelErr == nil {
		t.Error("a cancelled context read the target")
	}
}
