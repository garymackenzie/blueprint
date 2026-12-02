package desired

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

const header = "apiVersion: desired.blueprint.dev/v1alpha1\n"

func TestParseDecodes(t *testing.T) {
	t.Parallel()
	src := header + `kind: Site
metadata: {fleet: retail, name: site-0042}
labels: {blueprint.io/approval: always}
locks: ["os.sysctls[vm.swappiness]"]
os:
  sysctls:
    vm.swappiness: {value: 10}      # a number is fine for a string field
  packages: {telnet: {ensure: absent}, old: {remove: true}}
  units: {chronyd.service: {enabled: true}}
firmware:
  "HPE/ProLiant DL360 Gen11":
    bios: {secureBoot: true, attributes: {WorkloadProfile: Virtualization, x: [1, 2.5, null, "s"], big: 9007199254740993}}
workloads:
  manifests:
    api:
      manifest: {apiVersion: apps/v1, kind: Deployment, metadata: {name: api}, spec: {replicas: 2}}
      ignore: [spec.replicas]
---
---
` + header + `kind: Group
metadata: {fleet: retail, name: asia}
priority: 10
selector: {matchExpressions: [{key: region, operator: In, values: [asia]}]}
`
	docs, probs := Parse("site.yaml", []byte(src))
	if len(probs) != 0 {
		t.Fatalf("problems: %v", probs)
	}
	if len(docs) != 2 {
		t.Fatalf("got %d docs, want 2", len(docs))
	}
	d := docs[0]
	tr := true
	want := Spec{
		OS: &OS{
			Sysctls:  map[string]*Sysctl{"vm.swappiness": {Value: "10"}},
			Packages: map[string]*Package{"telnet": {Ensure: EnsureAbsent}, "old": {Remove: true}},
			Units:    map[string]*Unit{"chronyd.service": {Enabled: &tr}},
		},
		Firmware: map[string]*FirmwareBaseline{"HPE/ProLiant DL360 Gen11": {BIOS: &BIOS{
			SecureBoot: &tr,
			Attributes: map[string]any{
				"WorkloadProfile": "Virtualization", "x": []any{json.Number("1"), json.Number("2.5"), nil, "s"}, "big": json.Number("9007199254740993"),
			},
		}}},
		Workloads: &Apps{Manifests: map[string]*Manifest{"api": {
			Manifest: map[string]any{
				"apiVersion": "apps/v1", "kind": "Deployment",
				"metadata": map[string]any{"name": "api"}, "spec": map[string]any{"replicas": json.Number("2")},
			},
			Ignore: []string{"spec.replicas"},
		}}},
	}
	if diff := cmp.Diff(want, d.Spec); diff != "" {
		t.Errorf("spec (-want +got):\n%s", diff)
	}
	if d.Kind != KindSite || d.Metadata != (Metadata{Fleet: "retail", Name: "site-0042"}) || d.Labels["blueprint.io/approval"] != "always" {
		t.Errorf("header = %v %+v %v", d.Kind, d.Metadata, d.Labels)
	}
	if got := d.Source.At(Path{"os", "sysctls", "vm.swappiness", "value"}); got != (Pos{8, 21}) {
		t.Errorf("position of value = %+v, want 8:21", got)
	}
	if got := d.Source.At(Path{"os", "packages", "nope"}); got != (Pos{9, 3}) {
		t.Errorf("position falls back to the nearest ancestor: %+v, want 9:3", got)
	}
	if g := docs[1]; g.Priority != 10 || g.Selector.MatchExpressions[0].Operator != OpIn {
		t.Errorf("group = %+v", g)
	}
}

func TestParseProblems(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, src string
		want      []string // ValidationError.Error() of each, in order
	}{
		{
			"unknown field", header + "kind: Site\nmetadata: {fleet: f}\nos:\n  pakages: {}\n",
			[]string{"f.yaml:5:3: os.pakages: unknown field"},
		},
		{"duplicate key", header + "kind: Site\nkind: Group\n", []string{"f.yaml:3:1: kind: duplicate key"}},
		{"wrong type", header + "kind: Site\npriority: high\nos: {units: {a: {enabled: maybe}}}\n", []string{
			`f.yaml:3:11: priority: want a whole number, got "high"`,
			`f.yaml:4:27: os.units.a.enabled: want true or false, got "maybe"`,
		}},
		{"list and mapping", header + "locks: {a: b}\nos: {kernel: {args: x}}\nlabels: [a]\n", []string{
			"f.yaml:2:8: locks: want a list, got a mapping",
			`f.yaml:3:21: os.kernel.args: want a list, got "x"`,
			"f.yaml:4:9: labels: want a mapping, got a list",
		}},
		{"null string", header + "kind: ~\n", []string{"f.yaml:2:7: kind: want a string, got null"}},
		{"bad key", header + "labels: {? [a]: b}\n", []string{"f.yaml:2:12: labels: keys must be plain strings, got a list"}},
		{"alias", header + "labels: &l {a: b}\n", []string{"f.yaml:2:9: labels: YAML anchors and aliases aren't supported"}},
		{"alias in free form", header + "kubernetes: {config: {a: &x 1, b: *x}}\n", []string{
			"f.yaml:2:26: kubernetes.config.a: YAML anchors and aliases aren't supported",
			"f.yaml:2:35: kubernetes.config.b: YAML anchors and aliases aren't supported",
		}},
		{"free-form numbers", header + "cni: {config: {a: .inf, b: 18446744073709551615, c: !custom x}}\n", []string{
			"f.yaml:2:19: cni.config.a: number .inf can't be stored as JSON",
			"f.yaml:2:28: cni.config.b: number 18446744073709551615 is out of range",
			"f.yaml:2:53: cni.config.c: unsupported YAML tag !custom",
		}},
		{"apiVersion", "apiVersion: v1\nkind: Pod\n", []string{
			`f.yaml:1:13: apiVersion: unsupported apiVersion "v1"; want "desired.blueprint.dev/v1alpha1"`,
		}},
		{"syntax", header + "kind: [\n", []string{"f.yaml:2:1: line 2: did not find expected node content"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			docs, probs := Parse("f.yaml", []byte(tt.src))
			if len(docs) != 0 {
				t.Errorf("got %d docs, want none", len(docs))
			}
			got := make([]string, len(probs))
			for i, p := range probs {
				got[i] = p.Error()
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("problems (-want +got):\n%s", diff)
			}
			if err := probs.Err(); err == nil || !strings.Contains(err.Error(), tt.want[0]) {
				t.Errorf("Err() = %v", err)
			}
		})
	}
}

func TestParseEmpty(t *testing.T) {
	t.Parallel()
	docs, probs := Parse("e.yaml", []byte("# nothing\n---\n"))
	if len(docs) != 0 || probs.Err() != nil {
		t.Errorf("got %v, %v", docs, probs)
	}
}

// Parse never panics, and every problem has a message.
func FuzzParse(f *testing.F) {
	f.Add([]byte(header + "kind: Site\nos: {sysctls: {a: {value: 1}}}\n"))
	f.Add([]byte("a: &x [*x]\n"))
	f.Add([]byte(header + "workloads: {manifests: {a: {manifest: {k: [1, {b: c}]}}}}\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		_, probs := Parse("f.yaml", data)
		for _, p := range probs {
			if p.Msg == "" {
				t.Errorf("problem without a message: %+v", p)
			}
		}
	})
}
