package sim

import (
	"encoding/json"
	"testing"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/fwinv"
	"github.com/garymackenzie/blueprint/internal/agent/observe"
	"github.com/garymackenzie/blueprint/internal/agent/osinv"
	"github.com/garymackenzie/blueprint/internal/protocol"
)

type kindKey struct {
	layer      agentv1.Layer
	apiVersion string
	kind       string
}

func keyOf(r *agentv1.Resource) kindKey {
	k := r.GetKey()
	return kindKey{k.GetLayer(), k.GetApiVersion(), k.GetKind()}
}

// realKinds is what the real agents report, derived from their code: the
// node agent's OS inventory (osinv) and firmware report (fwinv); the
// cluster agent's watch list and the summaries it derives (observe).
func realKinds(t *testing.T) map[agentv1.AgentMode]map[kindKey]bool {
	t.Helper()
	node, cluster := map[kindKey]bool{}, map[kindKey]bool{}
	add := func(m map[kindKey]bool, rs []*agentv1.Resource, err error) {
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rs {
			m[keyOf(r)] = true
		}
	}
	inv := &osinv.Inventory{
		Packages: []osinv.Package{{Name: "p"}}, Snapshots: []osinv.Snapshot{{Number: 1}}, Sysctls: []osinv.Sysctl{{Key: "k"}},
		Units: []osinv.Unit{{Name: "u"}}, ManagedFiles: []osinv.ManagedFile{{Path: "/f"}},
		Kubernetes: []osinv.Distribution{{Name: "k3s"}}, Runtimes: []osinv.Runtime{{Name: "containerd"}},
	}
	rs, err := inv.Resources()
	add(node, rs, err)
	rs, err = (&fwinv.Report{Components: []fwinv.Component{{Key: "c"}}, BIOS: &fwinv.BIOS{}}).Resources()
	add(node, rs, err)

	sum := &observe.Summarizer{State: observe.NewState()}
	for _, k := range observe.DefaultKinds() {
		cluster[kindKey{k.Layer, k.APIVersion(), k.Kind}] = true
		obj := map[string]any{"metadata": map[string]any{"name": "cilium", "namespace": "kube-system"}}
		if k.Kind == "Node" {
			obj["status"] = map[string]any{"nodeInfo": map[string]any{"kubeletVersion": "v1.33.6+k3s1"}}
		}
		r, err := k.Report(obj)
		if err != nil {
			t.Fatal(err)
		}
		sum.Upsert(r)
	}
	add(cluster, sum.State.Resources(func(k *agentv1.ResourceKey) bool { return k.GetApiVersion() == observe.SummaryAPIVersion }), nil)
	status, sErr := observe.StatusResource(nil) // the watcher's coverage summary
	add(cluster, []*agentv1.Resource{status}, sErr)
	if len(cluster) < len(observe.DefaultKinds())+2 {
		t.Fatalf("expected the Cluster and CNI summaries too: %v", cluster)
	}
	return map[agentv1.AgentMode]map[kindKey]bool{agentv1.AgentMode_AGENT_MODE_NODE: node, agentv1.AgentMode_AGENT_MODE_CLUSTER: cluster}
}

// TestAgentsReportRealKinds fails if a simulated agent reports a kind, or a
// kind under a layer or apiVersion, that the real agent doesn't (#114).
func TestAgentsReportRealKinds(t *testing.T) {
	t.Parallel()
	real := realKinds(t)
	for _, s := range NewFleet("dev", 100, 11).Sites {
		for _, a := range s.Agents() {
			counts := map[string]int{}
			var release map[string]any
			for _, r := range a.Resources(nil) {
				if !real[a.Mode()][keyOf(r)] {
					t.Fatalf("%s %v: %s %q under layer %v: the real agent doesn't report that", s.Name, a.Mode(), r.GetKey().GetKind(), r.GetKey().GetApiVersion(), r.GetKey().GetLayer())
				}
				counts[r.GetKey().GetKind()]++
				if r.GetKey().GetKind() == "OSRelease" {
					if err := json.Unmarshal(r.GetJson(), &release); err != nil {
						t.Fatal(err)
					}
				}
			}
			if a.Mode() != agentv1.AgentMode_AGENT_MODE_NODE {
				if counts["Cluster"] != 1 || counts["CNI"] != 1 {
					t.Fatalf("%s: cluster agent without its summaries: %v", s.Name, counts)
				}
				continue
			}
			if n := counts["Package"]; n < 250 || n > 600 || release["packageCount"] != float64(n) {
				t.Fatalf("%s/%s: %d packages, OSRelease says %v", s.Name, a.Identity().GetNode(), n, release["packageCount"])
			}
			for _, k := range []string{"OSRelease", "Kernel", "Snapshot", "Sysctl", "SystemdUnit", "ManagedFile", "KubernetesDistribution", "ContainerRuntime"} {
				if counts[k] == 0 {
					t.Fatalf("%s/%s: no %s: %v", s.Name, a.Identity().GetNode(), k, counts)
				}
			}
		}
	}
}

// TestSharedPackagesDrift: packages are shared between agents; drifting one
// changes only that agent, keeps the count, and the state hash still matches
// the full state.
func TestSharedPackagesDrift(t *testing.T) {
	t.Parallel()
	s := NewFleet("dev", 1, 1).Sites[0]
	a, b := s.Agents()[1], s.Agents()[1]
	n, before := a.Len(), string(a.StateHash())
	f, err := a.Drift(agentv1.Layer_LAYER_OS, "Package", "", "openssh", func(m map[string]any) { m["versions"] = []string{"9.3p2-1.1.x86_64"} })
	if err != nil {
		t.Fatal(err)
	}
	if a.Len() != n || string(a.StateHash()) == before || string(b.StateHash()) != before {
		t.Fatalf("len %d→%d; hash changed %v; other agent changed %v", n, a.Len(), string(a.StateHash()) != before, string(b.StateHash()) != before)
	}
	_, hash, chunks := a.SnapshotChunks(1000)
	var all []*agentv1.Resource
	for _, c := range chunks {
		all = append(all, c...)
	}
	if h := protocol.HashOf(all); string(h.Bytes()) != string(hash) || len(all) != n {
		t.Fatalf("snapshot of %d resources (want %d) doesn't match its hash", len(all), n)
	}
	got := 0
	for _, r := range all {
		if r.GetKey().GetName() == "openssh" && r.GetKey().GetKind() == "Package" {
			got++
			if r != f.GetDelta().GetChanges()[0].GetResource() {
				t.Fatal("snapshot carries the old openssh")
			}
		}
	}
	if got != 1 {
		t.Fatalf("%d openssh packages in the snapshot", got)
	}
}
