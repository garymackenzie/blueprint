package drift

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/fwinv"
	"github.com/garymackenzie/blueprint/internal/agent/observe"
	"github.com/garymackenzie/blueprint/internal/agent/osinv"
	"github.com/garymackenzie/blueprint/internal/hub/invariants"
	"github.com/garymackenzie/blueprint/internal/hub/render"
)

// The retail test fleet: one rke2 cluster, a Dell and an HPE node, as the
// renderer's retail-europe golden describes it. Everything observed is
// built with the agents' own code, so a change to what they report
// breaks these tests, not production drift.
var (
	retail    = render.TargetID{Fleet: "retail", Site: "store-0001", Cluster: "pos"}
	clusterID = "retail/store-0001/pos"
	dellNode  = clusterID + "/node-a"
	hpeNode   = clusterID + "/node-b"
)

// fleet is a target's agents and reported objects, built up by a test.
type fleet struct {
	t       testing.TB
	agents  map[string]*invariants.Agent
	objects map[[4]string]invariants.Object // agent, kind, namespace, name
}

func newFleet(t testing.TB) *fleet {
	return &fleet{t: t, agents: map[string]*invariants.Agent{}, objects: map[[4]string]invariants.Object{}}
}

func (f *fleet) agent(id string, mode invariants.Mode) *invariants.Agent {
	a := &invariants.Agent{ID: id, Mode: mode, Synced: true}
	f.agents[id] = a
	return a
}

// add stores resources as agent reported them.
func (f *fleet) add(agent string, rs ...*agentv1.Resource) {
	for _, r := range rs {
		k := r.GetKey()
		f.put(agent, k.GetApiVersion(), k.GetKind(), k.GetNamespace(), k.GetName(), r.GetJson())
	}
}

func (f *fleet) put(agent, apiVersion, kind, ns, name string, body json.RawMessage) {
	f.objects[[4]string{agent, kind, ns, name}] = invariants.Object{
		Agent: agent, APIVersion: apiVersion, Kind: kind, Namespace: ns, Name: name, Body: body,
	}
}

// edit rewrites a stored object's body.
func (f *fleet) edit(agent, kind, ns, name string, change func(body map[string]any)) {
	f.t.Helper()
	k := [4]string{agent, kind, ns, name}
	o, ok := f.objects[k]
	if !ok {
		f.t.Fatalf("no %v to edit", k)
	}
	var body map[string]any
	if err := json.Unmarshal(o.Body, &body); err != nil {
		f.t.Fatal(err)
	}
	change(body)
	raw, err := json.Marshal(body)
	if err != nil {
		f.t.Fatal(err)
	}
	o.Body = raw
	f.objects[k] = o
}

func (f *fleet) drop(agent, kind, ns, name string) {
	f.t.Helper()
	k := [4]string{agent, kind, ns, name}
	if _, ok := f.objects[k]; !ok {
		f.t.Fatalf("no %v to drop", k)
	}
	delete(f.objects, k)
}

func (f *fleet) view() invariants.View {
	var agents []invariants.Agent
	for _, a := range f.agents {
		agents = append(agents, *a)
	}
	var objects []invariants.Object
	for _, o := range f.objects {
		objects = append(objects, o)
	}
	return invariants.NewView(agents, objects)
}

// kube reports a Kubernetes object as the cluster agent would.
func (f *fleet) kube(obj map[string]any) {
	f.t.Helper()
	kind, _ := obj["kind"].(string)
	for _, k := range observe.DefaultKinds() {
		if k.Kind == kind && k.APIVersion() == obj["apiVersion"] {
			r, err := k.Report(obj)
			if err != nil {
				f.t.Fatal(err)
			}
			f.add(clusterID, r)
			return
		}
	}
	f.t.Fatalf("the cluster agent doesn't watch %s", kind)
}

// coverage reports the cluster agent's watch coverage: every default kind
// watched unless states says otherwise ("" leaves it out).
func (f *fleet) coverage(states map[string]string) {
	f.t.Helper()
	var kinds []observe.KindCoverage
	for _, k := range observe.DefaultKinds() {
		state, set := states[k.Kind]
		if !set {
			state = observe.CoverageWatched
		}
		if state != "" {
			kinds = append(kinds, k.Coverage(state))
		}
	}
	r, err := observe.StatusResource(kinds)
	if err != nil {
		f.t.Fatal(err)
	}
	f.add(clusterID, r)
}

func obj(apiVersion, kind, ns, name string, rest map[string]any) map[string]any {
	meta := map[string]any{"name": name}
	if ns != "" {
		meta["namespace"] = ns
	}
	out := map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": meta}
	for k, v := range rest {
		out[k] = v
	}
	return out
}

func podTemplate(containers ...[2]string) map[string]any {
	var list []any
	for _, c := range containers {
		list = append(list, map[string]any{"name": c[0], "image": c[1]})
	}
	return map[string]any{"spec": map[string]any{"containers": list}}
}

// retailFleet is the retail cluster, in sync with its render.
func retailFleet(t testing.TB) *fleet {
	t.Helper()
	f := newFleet(t)
	f.agent(clusterID, invariants.ModeCluster)
	f.coverage(map[string]string{"Subscription": observe.CoverageAbsent})
	f.kube(obj("v1", "Namespace", "", "pos", nil))
	f.kube(obj("apps/v1", "DaemonSet", "kube-system", "cilium", map[string]any{
		"spec": map[string]any{"template": podTemplate([2]string{"cilium-agent", "quay.io/cilium/cilium:v1.18.2@sha256:0123"})},
	}))
	f.kube(obj("apps/v1", "DaemonSet", "longhorn-system", "longhorn-manager", map[string]any{
		"spec": map[string]any{"template": podTemplate([2]string{"longhorn-manager", "longhornio/longhorn-manager:v1.12.0"})},
	}))
	f.kube(obj("apps/v1", "Deployment", "pos", "pos-api", map[string]any{
		"spec": map[string]any{"replicas": 2, "template": podTemplate(
			[2]string{"api", "registry.example/pos-api:4.2.0"}, [2]string{"log-shipper", "registry.example/log-shipper:1.3.1"})},
	}))
	f.kube(obj("helm.cattle.io/v1", "HelmChart", "kube-system", "cert-manager", map[string]any{
		"spec": map[string]any{
			"chart": "cert-manager", "repo": "https://charts.jetstack.io", "version": "v1.19.1",
			"targetNamespace": "cert-manager", "valuesContent": "crds: {enabled: true}",
		},
	}))
	f.kube(obj("storage.k8s.io/v1", "CSIDriver", "", "driver.longhorn.io", map[string]any{"spec": map[string]any{"attachRequired": true}}))
	// In the exclusive namespace but not drift: owned, or always there.
	pod := obj("v1", "Pod", "pos", "pos-api-6d4b-x2x9q", map[string]any{"spec": podTemplate()["spec"]})
	pod["metadata"].(map[string]any)["ownerReferences"] = []any{map[string]any{"apiVersion": "apps/v1", "kind": "ReplicaSet", "name": "pos-api-6d4b", "controller": true}}
	f.kube(pod)
	f.kube(obj("v1", "ConfigMap", "pos", "kube-root-ca.crt", nil))

	yes := true
	for _, n := range []struct {
		id string
		fw fwinv.Report
	}{
		{dellNode, fwinv.Report{
			Status: fwinv.Status{State: "available", Vendor: "Dell", Model: "PowerEdge R660"},
			Components: []fwinv.Component{
				{Key: "bios", Class: "bios", ID: "BIOS", Name: "BIOS", Version: "2.4.4"},
				{Key: "idrac", Class: "bmc", ID: "iDRAC", Name: "Integrated Dell Remote Access Controller", Version: "7.10.70.00"},
			},
			BIOS: &fwinv.BIOS{SecureBoot: &fwinv.SecureBoot{Enabled: &yes}, BootMode: "Uefi"},
		}},
		{hpeNode, fwinv.Report{
			Status: fwinv.Status{State: "available", Vendor: "HPE", Model: "ProLiant DL360 Gen11"},
			Components: []fwinv.Component{
				{Key: "rom", Class: "bios", ID: "1", Name: "System ROM", Version: "U54 v2.42 (03/12/2026)"},
				{Key: "ilo", Class: "bmc", ID: "2", Name: "iLO 6", Version: "1.70 Sep 18 2026"},
				{Key: "nic", Class: "nic", ID: "3", Name: "Intel E810", Version: "4.40"},
			},
			BIOS: &fwinv.BIOS{
				SecureBoot: &fwinv.SecureBoot{Enabled: &yes}, BootMode: "Uefi",
				Virtualization: fwinv.Virtualization{CPU: &yes, IOMMU: &yes},
			},
		}},
	} {
		f.agent(n.id, invariants.ModeNode)
		inv := retailOS()
		f.node(n.id, &inv, &n.fw)
	}
	return f
}

// retailOS is a retail node's OS, in sync.
func retailOS() osinv.Inventory {
	return osinv.Inventory{
		Driver:  "sle-micro",
		Release: osinv.Release{ID: "sl-micro", VersionID: "6.1"},
		Packages: []osinv.Package{
			{Name: "chrony", Versions: []string{"4.5-150600.1.1.x86_64"}},
			{Name: "openssh", Versions: []string{"9.6p1-150600.6.3.1.x86_64"}},
		},
		Sysctls: []osinv.Sysctl{
			{Key: "fs.inotify.max_user_watches", Configured: "524288", Source: "/etc/sysctl.d/90-blueprint.conf"},
			{Key: "net.ipv4.ip_forward", Configured: "1", Source: "/etc/sysctl.d/90-blueprint.conf"},
			{Key: "vm.swappiness", Configured: "10", Source: "/etc/sysctl.d/90-blueprint.conf"},
		},
		Units: []osinv.Unit{
			{Name: "chronyd.service", State: "enabled", Active: "active"},
			{Name: "sshd.service", State: "enabled", Active: "active"},
		},
		ManagedFiles: []osinv.ManagedFile{{Path: "/etc/chrony.conf", SHA256: chronyConf}},
		Kubernetes: []osinv.Distribution{{
			Name: "rke2", Binary: "/usr/local/bin/rke2", Version: "v1.33.4+rke2r1",
			Config: map[string]any{"cni": "cilium", "disable": []any{"rke2-ingress-nginx"}},
		}},
	}
}

const chronyConf = "6e340b9cffb37a989ca544e6bb780a2c78901d3fb33738768511a30617afa01d"

// node replaces a node agent's report with inv and fw.
func (f *fleet) node(id string, inv *osinv.Inventory, fw *fwinv.Report) {
	f.t.Helper()
	for k := range f.objects {
		if k[0] == id {
			delete(f.objects, k)
		}
	}
	var rs []*agentv1.Resource
	if inv != nil {
		r, err := inv.Resources()
		if err != nil {
			f.t.Fatal(err)
		}
		rs = append(rs, r...)
	}
	if fw != nil {
		r, err := fw.Resources()
		if err != nil {
			f.t.Fatal(err)
		}
		rs = append(rs, r...)
	}
	f.add(id, rs...)
}

// retailRender is the renderer's golden render of the retail cluster.
func retailRender(t testing.TB) render.Stored {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "render", "testdata", "golden", "retail-europe-rke2-cluster.json"))
	if err != nil {
		t.Fatal(err)
	}
	var res render.Result
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	res.ID = retail
	return render.Stored{Result: res, Revision: 7}
}

// withBody is st with its body changed, and its digest to match.
func withBody(t testing.TB, st render.Stored, change func(*render.Rendered)) render.Stored {
	t.Helper()
	body, err := st.Decode()
	if err != nil {
		t.Fatal(err)
	}
	change(body)
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	st.Body, st.Digest = raw, hex.EncodeToString(sum[:])
	return st
}

// findItem returns the body's item with kind and name.
func findItem(t testing.TB, body *render.Rendered, kind, name string) *render.Item {
	t.Helper()
	i := slices.IndexFunc(body.Items, func(it render.Item) bool { return it.Key.Kind == kind && it.Key.Name == name })
	if i < 0 {
		t.Fatalf("no %s %s in the render", kind, name)
	}
	return &body.Items[i]
}
