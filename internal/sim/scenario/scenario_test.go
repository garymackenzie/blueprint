package scenario

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/google/go-cmp/cmp"

	"github.com/garymackenzie/blueprint/internal/sim"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

const sysctlYAML = `apiVersion: scenarios.blueprint.dev/v1alpha1
kind: DriftScenario
id: os-wrong-sysctl
title: vm.swappiness changed by hand
layer: os
sites: {profile: {source: sim}, minNodes: 1}
inject:
  sim:
    - agent: node-1
      edit: {kind: Sysctl, name: vm.swappiness, set: {configured: "60", live: "60"}}
expect:
  entries:
    - {layer: os, state: drifted, agent: node-1, kind: Sysctl, name: vm.swappiness, path: configured,
       expected: "10", actual: "60", from: "os.sysctls[vm.swappiness].value"}
  invariants: []
`

const cleanYAML = `apiVersion: scenarios.blueprint.dev/v1alpha1
kind: CleanFleet
unknowns:
  - sites: {hardware: Raspberry Pi}
    entries: [{layer: firmware, state: unknown, agent: each-node, reason: no inventory}]
    invariants: [secure-boot-enabled]
`

func load(t *testing.T, files map[string]string) (*Catalog, error) {
	t.Helper()
	fsys := fstest.MapFS{}
	for name, data := range files {
		fsys[name] = &fstest.MapFile{Data: []byte(data)}
	}
	return Load(fsys)
}

func TestLoad(t *testing.T) {
	t.Parallel()
	c, err := load(t, map[string]string{"os-wrong-sysctl.yaml": sysctlYAML, "clean.yaml": cleanYAML, "README.md": "ignored"})
	if err != nil {
		t.Fatal(err)
	}
	s, ok := c.Get("os-wrong-sysctl")
	if !ok || s.Count() != 2 || len(c.Clean.Unknowns) != 1 || s.Inject.Sim[0].Edit.Set["live"] != "60" {
		t.Fatalf("loaded %+v", c)
	}
	if _, ok := c.Get("nope"); ok {
		t.Fatal("found a scenario that isn't there")
	}
	if string(s.Expect.Entries[0].Expected) != `"10"` {
		t.Fatalf("expected %s", s.Expect.Entries[0].Expected)
	}
	empty, err := load(t, nil)
	if err != nil || empty.Clean == nil || len(empty.Scenarios) != 0 {
		t.Fatalf("empty catalogue: %+v, %v", empty, err)
	}
}

func TestLoadRejects(t *testing.T) {
	t.Parallel()
	edit := func(old, repl string) string {
		if !strings.Contains(sysctlYAML, old) {
			t.Fatalf("no %q", old)
		}
		return strings.Replace(sysctlYAML, old, repl, 1)
	}
	tests := map[string]map[string]string{
		"unknown key (strict)":    {"os-wrong-sysctl.yaml": edit("  invariants: []", "  invariants: []\n  fingerprint: {group: a}")},
		"id not the file name":    {"other.yaml": sysctlYAML},
		"bad layer":               {"os-wrong-sysctl.yaml": edit("layer: os\n", "layer: storage\n")},
		"bad agent":               {"os-wrong-sysctl.yaml": edit("- agent: node-1", "- agent: hub")},
		"node beyond minNodes":    {"os-wrong-sysctl.yaml": edit("- agent: node-1", "- agent: node-2")},
		"two operations":          {"os-wrong-sysctl.yaml": edit("      edit:", "      remove: {kind: Package, name: a}\n      edit:")},
		"bad path":                {"os-wrong-sysctl.yaml": edit(`configured: "60"`, `"a..b": "60"`)},
		"expects nothing":         {"os-wrong-sysctl.yaml": strings.Split(sysctlYAML, "expect:")[0] + "expect: {entries: [], invariants: []}\n"},
		"unknown in a scenario":   {"os-wrong-sysctl.yaml": edit("state: drifted", "state: unknown")},
		"real step with context":  {"os-wrong-sysctl.yaml": sysctlYAML + "real:\n  steps: [{run: [kubectl, --context=x, get, pods], revert: [kubectl, get, pods]}]\n  expect: {invariants: [x]}\n"},
		"real step not kubectl":   {"os-wrong-sysctl.yaml": sysctlYAML + "real:\n  steps: [{run: [sh, -c, x], revert: [kubectl, get, pods]}]\n  expect: {invariants: [x]}\n"},
		"unknown kind":            {"x.yaml": "kind: Other\n"},
		"two clean lists":         {"a.yaml": cleanYAML, "b.yaml": cleanYAML},
		"clean entry not unknown": {"clean.yaml": strings.Replace(cleanYAML, "state: unknown", "state: drifted", 1)},
		"not YAML":                {"x.yaml": "{"},
	}
	for name, files := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := load(t, files); !errors.Is(err, ErrInvalid) {
				t.Fatalf("got %v, want ErrInvalid", err)
			}
		})
	}
}

func target(site string, labels map[string]string, nodes ...string) Target {
	return Target{Fleet: "dev", Site: site, Cluster: "edge-1", Labels: labels, Nodes: nodes}
}

func TestSelect(t *testing.T) {
	t.Parallel()
	hpe, pi := map[string]string{"hardware": "HPE"}, map[string]string{"hardware": "Pi"}
	targets := []Target{
		target("s1", hpe, "node-1"), target("s2", pi, "node-1"), target("s3", hpe, "node-1", "node-2"),
		target("s4", hpe, "node-1", "node-2"), target("s5", pi, "node-1"), target("s6", hpe, "node-1"),
	}
	wants := []Want{
		{ID: "any-hpe", Profile: hpe, Count: 2},
		{ID: "two-nodes", Profile: hpe, MinNodes: 2, Count: 2},
		{ID: "pi", Profile: pi, Count: 1},
	}
	got, err := Select(wants, targets)
	if err != nil {
		t.Fatal(err)
	}
	sites := func(ts []Target) (out []string) {
		for _, t := range ts {
			out = append(out, t.Site)
		}
		return out
	}
	// two-nodes has the fewest candidates, so it chooses before any-hpe.
	want := map[string][]string{"two-nodes": {"s3", "s4"}, "any-hpe": {"s1", "s6"}, "pi": {"s2"}}
	for id, w := range want {
		if diff := cmp.Diff(w, sites(got[id])); diff != "" {
			t.Errorf("%s (-want +got):\n%s", id, diff)
		}
	}
	if _, err := Select(wants, targets[:4]); !errors.Is(err, ErrNoSites) || !strings.Contains(err.Error(), "any-hpe needs 2") {
		t.Fatalf("too few sites: %v", err)
	}
}

func TestSetPath(t *testing.T) {
	t.Parallel()
	body := func() map[string]any {
		var m map[string]any
		_ = json.Unmarshal([]byte(`{"spec":{"containers":[{"name":"a","image":"x"},{"name":"b","image":"y"}]},"keep":1,"gone":2}`), &m)
		return m
	}
	tests := []struct {
		path string
		v    any
		want string // JSON, or "error"
	}{
		{"spec.containers[name=b].image", "z", `{"gone":2,"keep":1,"spec":{"containers":[{"image":"x","name":"a"},{"image":"z","name":"b"}]}}`},
		{"spec.containers.0.image", "z", `{"gone":2,"keep":1,"spec":{"containers":[{"image":"z","name":"a"},{"image":"y","name":"b"}]}}`},
		{"gone", nil, `{"keep":1,"spec":{"containers":[{"image":"x","name":"a"},{"image":"y","name":"b"}]}}`},
		{"metadata.annotations[a.b/c]", "v", `{"gone":2,"keep":1,"metadata":{"annotations":{"a.b/c":"v"}},"spec":{"containers":[{"image":"x","name":"a"},{"image":"y","name":"b"}]}}`},
		{"spec.containers[name=c].image", "z", "error"},
		{"spec.containers[name=a]", "z", "error"},
		{"keep.x", "z", "error"},
	}
	for _, tt := range tests {
		p, err := desired.ParsePath(tt.path)
		if err != nil {
			t.Fatal(err)
		}
		b := body()
		err = setPath(b, p, tt.v)
		if tt.want == "error" {
			if err == nil {
				t.Errorf("%s: no error", tt.path)
			}
			continue
		}
		got, _ := json.Marshal(b)
		if err != nil || string(got) != tt.want {
			t.Errorf("%s: %s, %v\nwant %s", tt.path, got, err, tt.want)
		}
	}
}

func TestInjectAndRevertSim(t *testing.T) {
	t.Parallel()
	c, err := load(t, map[string]string{"os-wrong-sysctl.yaml": sysctlYAML})
	if err != nil {
		t.Fatal(err)
	}
	s, _ := c.Get("os-wrong-sysctl")
	agents := sim.NewFleetWith("dev", 1, 1, sim.FleetOptions{Clean: true}).Sites[0].Agents()
	node := agents[1]
	before := string(node.StateHash())
	frames, err := InjectSim(s, agents)
	if err != nil || len(frames) != 1 || !strings.Contains(string(frames[0].GetDelta().GetChanges()[0].GetResource().GetJson()), `"configured":"60"`) {
		t.Fatalf("inject: %v, %v", frames, err)
	}
	if _, err = InjectSim(s, agents); err == nil {
		t.Fatal("injecting twice should fail")
	}
	if frames, err = RevertSim(s, agents); err != nil || len(frames) != 1 || string(node.StateHash()) != before {
		t.Fatalf("revert: %v, %v", frames, err)
	}
	if _, err := RevertSim(s, agents); !errors.Is(err, sim.ErrInjection) {
		t.Fatalf("revert of nothing: %v", err)
	}
	// A change that fails on one agent leaves the others as they were.
	bad := *s
	bad.ID = "bad"
	bad.Inject.Sim = append(bad.Inject.Sim, SimChange{Agent: "cluster", Remove: &Ref{Kind: "Pod", Name: "nope"}})
	if _, err := InjectSim(&bad, agents); err == nil || string(node.StateHash()) != before || len(node.Injected()) != 0 {
		t.Fatalf("partial injection: %v, journal %v", err, node.Injected())
	}
	if _, err := InjectSim(s, agents[:1]); err == nil || !strings.Contains(err.Error(), "no node-1 agent") {
		t.Fatalf("missing agent: %v", err)
	}
}

// The embedded catalogue loads, with a clean list.
func TestBuiltin(t *testing.T) {
	t.Parallel()
	c, err := Builtin()
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Scenarios) == 0 || len(c.Clean.Unknowns) == 0 {
		t.Fatalf("catalogue %+v", c)
	}
	layersSeen := map[Layer]bool{}
	for _, s := range c.Scenarios {
		layersSeen[s.Layer] = true
		if s.Count() < 2 {
			t.Errorf("%s runs on %d sites: two same-profile sites are compared", s.ID, s.Count())
		}
	}
	for l := range layers {
		if !layersSeen[l] {
			t.Errorf("no scenario in the %s layer", l)
		}
	}
	// #37's acceptance criteria and PLAN §7 name these faults.
	for _, id := range []string{
		"fw-bios-setting", "fw-below-baseline", "os-missing-package", "os-wrong-sysctl", "k8s-version-skew", "cni-config-drift",
		"op-cr-changed", "wl-wrong-image-digest", "longhorn-replica-count", "inv-privileged-pod", "wl-annotation-injection", "ext-argo-managed",
	} {
		if _, ok := c.Get(id); !ok {
			t.Errorf("no %s scenario", id)
		}
	}
}
