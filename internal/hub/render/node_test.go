package render

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/garymackenzie/blueprint/internal/agent/fwinv"
	"github.com/garymackenzie/blueprint/internal/agent/osinv"
)

func TestFirmwareAndKubernetesItems(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		yaml string
		want []string
	}{
		{
			name: "firmware baselines per hardware model",
			yaml: `kind: Global
metadata: {fleet: f}
firmware:
  HPE/ProLiant DL360 Gen11:
    components:
      rom: {class: bios, match: "System ROM", version: "U54 v2.42"}
      ilo: {class: bmc, versions: ["1.68", "1.70"]}
    bios:
      secureBoot: true
      bootMode: Uefi
      virtualization: {cpu: true, sriov: false}
      powerProfile: performance
      attributes: {WorkloadProfile: Virtualization}
`,
			want: []string{
				`node.blueprint.dev/BIOSSettings//bios nodes=each hw=HPE/ProLiant DL360 Gen11 layer=1 present` +
					` | secureBoot.enabled equal true | bootMode equal "Uefi" | virtualization.cpu equal true | virtualization.sriov equal false` +
					` | powerProfile.normalized equal "performance" | attributes.WorkloadProfile equal "Virtualization"`,
				`node.blueprint.dev/FirmwareComponent// nodes=each hw=HPE/ProLiant DL360 Gen11 match=bios:System ROM layer=1 present | version equal "U54 v2.42"`,
				`node.blueprint.dev/FirmwareComponent// nodes=each hw=HPE/ProLiant DL360 Gen11 match=bmc: layer=1 present | version oneOf ["1.68","1.70"]`,
			},
		},
		{
			name: "kubernetes distribution",
			yaml: `kind: Global
metadata: {fleet: f}
kubernetes: {distribution: k3s, version: ">= v1.33.4+k3s1", config: {disable: [traefik], flannel-backend: none}}
`,
			want: []string{
				`node.blueprint.dev/KubernetesDistribution//k3s nodes=each layer=3 present` +
					` | version version(kubernetes) ">= v1.33.4+k3s1" | config.disable equal ["traefik"] | config.flannel-backend equal "none"`,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := summaries(items(t, resolve(t, tt.yaml, site)))
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("items (-want +got):\n%s", diff)
			}
		})
	}
}

// Every path an item expects exists in what the node agents report, so a
// rename on either side fails here rather than as drift on every node.
func TestNodeItemPathsExistInReports(t *testing.T) {
	t.Parallel()
	for _, v := range []string{osinv.APIVersion, fwinv.APIVersion} {
		if g, _, _ := strings.Cut(v, "/"); g != NodeGroup {
			t.Errorf("node agents report group %s, render uses %s", g, NodeGroup)
		}
	}
	yes := true
	// The OSRelease summary as the agent itself builds it.
	inv := &osinv.Inventory{Release: osinv.Release{ID: "x", VersionID: "1"}}
	res, err := inv.Resources()
	if err != nil {
		t.Fatal(err)
	}
	var osRelease json.RawMessage
	for _, r := range res {
		if r.GetKey().GetKind() == "OSRelease" {
			osRelease = r.GetJson()
		}
	}
	reports := map[string]any{
		"OSRelease":   osRelease,
		"Kernel":      osinv.Kernel{Cmdline: "quiet"},
		"Package":     osinv.Package{Name: "x", Versions: []string{"1"}},
		"Sysctl":      osinv.Sysctl{Key: "x", Configured: "1"},
		"SystemdUnit": osinv.Unit{Name: "x", State: "enabled", Active: "active"},
		"ManagedFile": osinv.ManagedFile{Path: "/x", SHA256: "x"},
		"KubernetesDistribution": osinv.Distribution{
			Name: "k3s", Version: "v1", Config: map[string]any{"disable": []any{"traefik"}, "flannel-backend": "none"},
		},
		"FirmwareComponent": fwinv.Component{Class: "bios", Version: "1"},
		"BIOSSettings": fwinv.BIOS{
			SecureBoot: &fwinv.SecureBoot{Enabled: &yes}, BootMode: "Uefi",
			Virtualization: fwinv.Virtualization{CPU: &yes, SRIOV: &yes},
			PowerProfile:   fwinv.PowerProfile{Normalized: "performance"},
			Attributes:     map[string]any{"WorkloadProfile": "x"},
		},
	}
	eff := resolve(t, `kind: Global
metadata: {fleet: f}
firmware:
  HPE/DL360:
    components: {rom: {class: bios, version: "1"}}
    bios: {secureBoot: true, bootMode: Uefi, virtualization: {cpu: true, sriov: true}, powerProfile: performance, attributes: {WorkloadProfile: x}}
os:
  release: {id: x, versionId: "1"}
  kernel: {args: [quiet]}
  packages: {x: {version: "1"}}
  sysctls: {x: {value: "1"}}
  units: {x.service: {enabled: true, active: true}}
  files: {/x: {sha256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}}
kubernetes: {distribution: k3s, version: v1.33.4+k3s1, config: {disable: [traefik], flannel-backend: none}}
`, site)
	for _, it := range items(t, eff) {
		raw, err := json.Marshal(reports[it.Key.Kind])
		if err != nil || string(raw) == "null" {
			t.Fatalf("no sample report for %s", it.Key.Kind)
		}
		var body any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatal(err)
		}
		for _, e := range it.Expect {
			if _, ok := Field(body, e.Path); !ok {
				t.Errorf("%s: %s is not in the reported body %s", it.Key.Kind, e.Path, raw)
			}
		}
	}
}
