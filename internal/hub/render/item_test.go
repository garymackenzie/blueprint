package render

import (
	"encoding/json"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/garymackenzie/blueprint/pkg/desired"
)

var site = desired.Target{Site: "s1", Cluster: "c1", SiteLabels: map[string]string{"region": "asia"}}

func TestOSItems(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		yaml string
		want []string
	}{
		{
			name: "os",
			yaml: `kind: Global
metadata: {fleet: f}
os:
  release: {id: sl-micro, versionId: "6.1"}
  kernel: {args: [quiet, "console=ttyS0"]}
  packages:
    chrony: {}
    openssh: {version: ">= 9.6p1"}
    telnet: {ensure: absent}
  sysctls:
    net.core.rmem: {value: "4096   87380\t6291456"}
  units:
    chronyd.service: {enabled: true, active: true}
    cups.service: {enabled: false, active: false}
  files:
    /etc/motd: {sha256: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}
`,
			want: []string{
				`node.blueprint.dev/Kernel//kernel nodes=each layer=2 present | cmdline containsAll ["quiet","console=ttyS0"]`,
				`node.blueprint.dev/ManagedFile///etc/motd nodes=each layer=2 present | sha256 equal "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"`,
				`node.blueprint.dev/OSRelease//os nodes=each layer=2 present | release.id equal "sl-micro" | release.versionId equal "6.1"`,
				`node.blueprint.dev/Package//chrony nodes=each layer=2 present`,
				`node.blueprint.dev/Package//openssh nodes=each layer=2 present | versions version(rpm) ">= 9.6p1"`,
				`node.blueprint.dev/Package//telnet nodes=each layer=2 absent`,
				`node.blueprint.dev/Sysctl//net.core.rmem nodes=each layer=2 present | configured equal "4096 87380 6291456"`,
				`node.blueprint.dev/SystemdUnit//chronyd.service nodes=each layer=2 present | state equal "enabled" | active equal "active"`,
				`node.blueprint.dev/SystemdUnit//cups.service nodes=each layer=2 present | state oneOf ["disabled","masked"] | active oneOf ["failed","inactive"]`,
			},
		},
		{name: "nothing desired", yaml: "kind: Global\nmetadata: {fleet: f}\n"},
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

func TestItemsNameTheScopeBehindEachValue(t *testing.T) {
	t.Parallel()
	eff := resolve(t, `kind: Global
metadata: {fleet: f}
os:
  packages: {openssh: {version: ">= 9.6p1"}, chrony: {}}
---
kind: Group
metadata: {fleet: f, name: asia}
selector: {matchLabels: {region: asia}}
os:
  packages: {openssh: {version: ">= 9.8p1"}}
---
kind: Site
metadata: {fleet: f, name: s1}
os:
  packages: {chrony: {}}
`, site)
	byName := map[string]Item{}
	for _, it := range items(t, eff) {
		byName[it.Key.Name] = it
	}
	openssh := byName["openssh"]
	if got := openssh.Expect[0].SetBy; got.Scope != "Group asia" || got.File != "doc1.yaml" || got.Line != 6 {
		t.Errorf("openssh version set by %+v, want Group asia at doc1.yaml:6", got)
	}
	if openssh.Expect[0].From != "os.packages.openssh.version" || openssh.From != "os.packages.openssh" {
		t.Errorf("from = %s, %s", openssh.Expect[0].From, openssh.From)
	}
	if got := openssh.SetBy.Scope; got != "Group asia" {
		t.Errorf("openssh entry set by %s: the most specific scope under it", got)
	}
	// An empty entry adds nothing to the inherited one (ADR-0020).
	if got := byName["chrony"].SetBy.Scope; got != "Global" {
		t.Errorf("chrony entry set by %s, want Global", got)
	}
}

func TestField(t *testing.T) {
	t.Parallel()
	var body any
	if err := json.Unmarshal([]byte(`{"spec":{"containers":[{"name":"api","image":"a:1"},{"name":"log"}],"n":1},"x.y":{"z":true}}`), &body); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]any{
		"spec.containers[name=api].image": "a:1",
		"spec.n":                          float64(1),
		"[x.y].z":                         true,
	} {
		if got, ok := Field(body, path); !ok || got != want {
			t.Errorf("Field(%s) = %v, %v; want %v", path, got, ok, want)
		}
	}
	for _, path := range []string{"spec.missing", "spec.containers[name=db]", "spec.containers.0", "spec.n.deeper", "[unclosed"} {
		if got, ok := Field(body, path); ok {
			t.Errorf("Field(%s) = %v, want not found", path, got)
		}
	}
}
