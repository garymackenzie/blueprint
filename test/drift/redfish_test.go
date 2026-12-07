package drift

import (
	"encoding/json"
	"io/fs"
	"os"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/google/go-cmp/cmp"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/fwinv"
	"github.com/garymackenzie/blueprint/internal/agent/observe"
	"github.com/garymackenzie/blueprint/internal/agent/redfish"
	"github.com/garymackenzie/blueprint/internal/agent/redfish/redfishtest"
	"github.com/garymackenzie/blueprint/internal/hub/invariants"
	"github.com/garymackenzie/blueprint/internal/sim"
	"github.com/garymackenzie/blueprint/internal/sim/scenario"
)

const hpeMockup = "../../internal/agent/fwinv/testdata/hpe-ilo6"

// collect runs the node agent's real firmware collector against the
// recorded HPE iLO 6 mockup, with the System ROM's version overlaid.
func collect(t *testing.T, romVersion string) []*agentv1.Resource {
	t.Helper()
	mockup := fstest.MapFS{}
	err := fs.WalkDir(os.DirFS(hpeMockup), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := fs.ReadFile(os.DirFS(hpeMockup), p)
		mockup[p] = &fstest.MapFile{Data: data}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	rom := "redfish/v1/UpdateService/FirmwareInventory/2/index.json"
	old := string(mockup[rom].Data)
	if !strings.Contains(old, "U54 v2.42 (03/12/2026)") {
		t.Fatalf("the mockup's System ROM changed: %s", old)
	}
	mockup[rom] = &fstest.MapFile{Data: []byte(strings.ReplaceAll(old, "U54 v2.42 (03/12/2026)", romVersion))}
	srv := redfishtest.New(t, mockup, redfishtest.Options{Username: "ro", Password: "pw"})
	c, err := redfish.New(redfish.Config{Endpoint: srv.URL, Username: "ro", Password: "pw"})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := fwinv.Collect(t.Context(), c, "37383638-3330-5a43-3244-315830414243")
	if err != nil {
		t.Fatal(err)
	}
	rs, err := rep.Resources()
	if err != nil {
		t.Fatal(err)
	}
	return rs
}

// firmwareFrom replaces what a simulated node reports for its firmware
// with what the real collector reported.
func firmwareFrom(a *sim.Agent, rs []*agentv1.Resource) []sim.Change {
	var changes []sim.Change
	_, _, chunks := a.SnapshotChunks(1 << 20)
	for _, c := range chunks {
		for _, r := range c {
			if k := r.GetKey(); k.GetLayer() == agentv1.Layer_LAYER_FIRMWARE {
				changes = append(changes, sim.Change{Kind: k.GetKind(), Name: k.GetName(), Remove: true})
			}
		}
	}
	for _, r := range rs {
		k := r.GetKey()
		changes = append(changes, sim.Change{Kind: k.GetKind(), Name: k.GetName(), Add: &sim.NewResource{
			Layer: k.GetLayer(), APIVersion: k.GetApiVersion(), Body: json.RawMessage(r.GetJson()),
		}})
	}
	return changes
}

// fw-below-baseline through the real firmware collector: an HPE node
// whose firmware comes from the recorded iLO 6 mockup is clean, and one
// release behind on the System ROM gives exactly the scenario's entries.
func TestFirmwareBelowBaselineThroughRedfish(t *testing.T) {
	t.Parallel()
	c := catalog(t)
	sc, ok := c.Get("fw-below-baseline")
	if !ok {
		t.Fatal("no fw-below-baseline scenario")
	}
	o, fl := newOffline(t)
	var tg scenario.Target
	for _, s := range fl.Sites {
		if s.Labels()["hardware"] == "HPE" {
			tg = TargetOf(s)
			break
		}
	}
	node := o.agents[tg.Site][1]
	clean, cleanDigest := o.report(tg.Site)
	for _, step := range []struct {
		rom  string
		want *scenario.Expect
	}{{"U54 v2.42 (03/12/2026)", nil}, {"U54 v2.40 (11/20/2025)", &sc.Expect}} {
		if _, err := node.Inject("redfish", firmwareFrom(node, collect(t, step.rom))); err != nil {
			t.Fatal(err)
		}
		rep, _ := o.report(tg.Site)
		if problems := scenario.Check(rep, tg, c.Clean, step.want); len(problems) > 0 {
			t.Errorf("System ROM %s on %s:\n  %s", step.rom, tg.Site, strings.Join(problems, "\n  "))
		}
		if _, err := node.Revert("redfish"); err != nil {
			t.Fatal(err)
		}
	}
	if after, digest := o.report(tg.Site); digest != cleanDigest {
		t.Errorf("reverted report differs:\n%s", cmp.Diff(clean, after))
	}
}

// A real k3d site of the dev fleet, modelled: only the cluster agent, with
// the baseline objects dev-fleet.sh applies. It reports only the clean
// fleet's unknowns for real sites (one per node layer).
func TestRealSiteCleanOffline(t *testing.T) {
	t.Parallel()
	o, _ := newOffline(t)
	tg := scenario.Target{Fleet: Fleet, Site: "real-0001", Cluster: "bp-dev-1", Labels: map[string]string{"source": "real"}}
	id := tg.AgentID("cluster")
	kinds := map[string]observe.Kind{}
	var coverage []observe.KindCoverage
	for _, k := range observe.DefaultKinds() {
		kinds[k.Kind] = k
		state := observe.CoverageWatched
		if k.Group == "longhorn.io" || k.Group == "operators.coreos.com" {
			state = observe.CoverageAbsent
		}
		coverage = append(coverage, k.Coverage(state))
	}
	var objects []invariants.Object
	add := func(r *agentv1.Resource, err error) {
		if err != nil {
			t.Fatal(err)
		}
		k := r.GetKey()
		objects = append(objects, invariants.Object{Agent: id, APIVersion: k.GetApiVersion(), Kind: k.GetKind(), Namespace: k.GetNamespace(), Name: k.GetName(), Body: r.GetJson()})
	}
	add(observe.StatusResource(coverage))
	for _, ns := range []string{"default", "kube-system", "blueprint-system", "scenario"} {
		add(kinds["Namespace"].Report(map[string]any{"metadata": map[string]any{"name": ns}}))
	}
	add(kinds["Node"].Report(map[string]any{
		"metadata": map[string]any{"name": "k3d-bp-dev-1-server-0"},
		"status":   map[string]any{"nodeInfo": map[string]any{"kubeletVersion": "v1.33.6+k3s1"}},
	}))
	add(kinds["Deployment"].Report(map[string]any{
		"metadata": map[string]any{"name": "pinned", "namespace": "scenario"},
		"spec": map[string]any{"replicas": 0, "template": map[string]any{"spec": map[string]any{"containers": []any{
			map[string]any{"name": "app", "image": "registry.example.com/scenario/app@sha256:1111111111111111111111111111111111111111111111111111111111111111"},
		}}}},
	}))
	add(kinds["ConfigMap"].Report(map[string]any{"metadata": map[string]any{"name": "kube-root-ca.crt", "namespace": "scenario"}}))
	add(kinds["Pod"].Report(map[string]any{
		"metadata": map[string]any{"name": "coredns-1", "namespace": "kube-system"},
		"spec":     map[string]any{"containers": []any{map[string]any{"name": "coredns", "image": "rancher/mirrored-coredns-coredns:1.12.3"}}},
	}))
	rep := o.compare(tg, []invariants.Agent{{ID: id, Mode: invariants.ModeCluster, Synced: true}}, objects)
	if problems := scenario.Check(rep, tg, catalog(t).Clean, nil); len(problems) > 0 {
		t.Errorf("clean real site:\n  %s", strings.Join(problems, "\n  "))
	}
}
