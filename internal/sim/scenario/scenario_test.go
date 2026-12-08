package scenario

import (
	"errors"
	"strings"
	"testing"
	"testing/fstest"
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
