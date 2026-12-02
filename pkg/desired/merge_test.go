package desired

import (
	"encoding/json"
	"math/rand/v2"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// set parses files (name → body without the apiVersion line) into a
// validated Set.
func set(t *testing.T, files map[string]string) *Set {
	t.Helper()
	var docs []Doc
	for _, name := range sortedKeys(files) {
		docs = append(docs, mustParse(t, name, header+files[name])...)
	}
	s, probs := NewSet(docs)
	if probs.Err() != nil {
		t.Fatalf("NewSet: %v", probs)
	}
	return s
}

var asia = Target{Site: "site-0042", Cluster: "edge-1", SiteLabels: map[string]string{"region": "asia", "k8s": "k3s"}}

var fleet = map[string]string{
	"global.yaml": `kind: Global
metadata: {fleet: retail}
labels: {blueprint.io/approval: usually}
os:
  kernel: {args: [quiet, splash]}
  packages: {chrony: {version: ">= 4.5"}, telnet: {ensure: absent}}
  sysctls: {net.ipv4.ip_forward: {value: "1"}, vm.swappiness: {value: "10"}}
kubernetes: {distribution: rke2, version: v1.33.4+rke2r1, config: {disable: [traefik]}}
workloads:
  manifests:
    api:
      manifest:
        apiVersion: apps/v1
        kind: Deployment
        metadata: {name: api, namespace: pos}
        spec: {template: {spec: {containers: [{name: api, image: "api:1"}, {name: log, image: "log:1"}]}}}
`,
	"groups/asia.yaml": `kind: Group
metadata: {fleet: retail, name: asia}
selector: {matchLabels: {region: asia}}
priority: 10
labels: {blueprint.io/maintenance-window: "sat 01:00-05:00 Asia/Tokyo"}
kubernetes: {distribution: k3s, version: v1.33.4+k3s1}
`,
	"groups/emea.yaml": `kind: Group
metadata: {fleet: retail, name: emea}
selector: {matchLabels: {region: emea}}
kubernetes: {version: v1.32.0+rke2r1}
`,
	"sites/site-0042.yaml": `kind: Site
metadata: {fleet: retail, name: site-0042}
labels: {blueprint.io/approval: always}
os:
  kernel: {args: [quiet]}
  packages: {tcpdump: {}, chrony: {}}
  sysctls: {vm.swappiness: {remove: true}}
workloads:
  manifests:
    api:
      manifest: {spec: {template: {spec: {containers: [{name: api, image: "api:2"}]}}}}
      ignore: [spec.replicas]
`,
	"sites/site-0042/edge-1.yaml": `kind: Cluster
metadata: {fleet: retail, site: site-0042, name: edge-1}
kubernetes: {version: v1.33.5+k3s1, config: {disable: [servicelb]}}
`,
}

func TestResolveMergesEveryLevel(t *testing.T) {
	t.Parallel()
	eff, probs := set(t, fleet).Resolve(asia)
	if probs.Err() != nil {
		t.Fatalf("problems: %v", probs)
	}
	if want := []string{"Global", "Group asia", "Site site-0042", "Cluster site-0042/edge-1"}; !cmp.Equal(eff.Scopes, want) {
		t.Errorf("scopes = %q, want %q", eff.Scopes, want)
	}
	if want := map[string]string{LabelApproval: "always", LabelMaintenanceWindow: "sat 01:00-05:00 Asia/Tokyo"}; !cmp.Equal(eff.Labels, want) {
		t.Errorf("labels = %v", eff.Labels)
	}
	k := eff.Spec.Kubernetes
	if k.Distribution != "k3s" || k.Version != "v1.33.5+k3s1" {
		t.Errorf("kubernetes = %s %s: group sets the distribution, cluster the version", k.Distribution, k.Version)
	}
	if got := k.Config["disable"]; !cmp.Equal(got, []any{"servicelb"}) {
		t.Errorf("a list of strings is replaced, got %v", got)
	}
	o := eff.Spec.OS
	if !cmp.Equal(o.Kernel.Args, []string{"quiet"}) {
		t.Errorf("kernel args = %q: typed lists are replaced", o.Kernel.Args)
	}
	wantPkgs := map[string]*Package{"chrony": {Version: ">= 4.5"}, "telnet": {Ensure: EnsureAbsent}, "tcpdump": {}}
	if diff := cmp.Diff(wantPkgs, o.Packages); diff != "" {
		t.Errorf("packages merge by key; an empty entry changes nothing (-want +got):\n%s", diff)
	}
	if _, ok := o.Sysctls["vm.swappiness"]; ok || o.Sysctls["net.ipv4.ip_forward"].Value != "1" {
		t.Errorf("sysctls = %v: remove drops only the removed entry", o.Sysctls)
	}
	api := eff.Spec.Workloads.Manifests["api"]
	containers := api.Manifest["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"]
	wantC := []any{map[string]any{"name": "api", "image": "api:2"}, map[string]any{"name": "log", "image": "log:1"}}
	if diff := cmp.Diff(wantC, containers); diff != "" {
		t.Errorf("named lists merge by name (-want +got):\n%s", diff)
	}
	if !cmp.Equal(api.Ignore, []string{"spec.replicas"}) || api.Manifest["kind"] != "Deployment" {
		t.Errorf("manifest = %v", api)
	}
	for path, want := range map[string]ScopeRef{
		"kubernetes.distribution":               {Scope: "Group asia", File: "groups/asia.yaml", Line: 7},
		"kubernetes.version":                    {Scope: "Cluster site-0042/edge-1", File: "sites/site-0042/edge-1.yaml", Line: 4},
		"os.packages.chrony.version":            {Scope: "Global", File: "global.yaml", Line: 7},
		"os.packages.tcpdump":                   {Scope: "Site site-0042", File: "sites/site-0042.yaml", Line: 7},
		"labels[blueprint.io/approval]":         {Scope: "Site site-0042", File: "sites/site-0042.yaml", Line: 4},
		"workloads.manifests.api.ignore":        {Scope: "Site site-0042", File: "sites/site-0042.yaml", Line: 13},
		"os.sysctls[net.ipv4.ip_forward].value": {Scope: "Global", File: "global.yaml", Line: 8},
	} {
		if got := eff.Explain[path]; got != want {
			t.Errorf("explain[%s] = %+v, want %+v", path, got, want)
		}
	}
	for _, gone := range []string{"os.sysctls[vm.swappiness].value", "kubernetes.config.disable"} {
		if got, ok := eff.Explain[gone]; ok && got.Scope == "Global" {
			t.Errorf("explain[%s] still names the replaced value's scope", gone)
		}
	}
}

func TestResolveOtherTargets(t *testing.T) {
	t.Parallel()
	s := set(t, fleet)
	eff, probs := s.Resolve(Target{Site: "site-0007", SiteLabels: map[string]string{"region": "emea"}})
	if probs.Err() != nil {
		t.Fatal(probs)
	}
	if !cmp.Equal(eff.Scopes, []string{"Global", "Group emea"}) || eff.Spec.Kubernetes.Version != "v1.32.0+rke2r1" || eff.Cluster != "" {
		t.Errorf("emea site: %v %s", eff.Scopes, eff.Spec.Kubernetes.Version)
	}
	// The site's nodes before they join a cluster: no Cluster document.
	eff, _ = s.Resolve(Target{Site: "site-0042", SiteLabels: asia.SiteLabels})
	if eff.Spec.Kubernetes.Version != "v1.33.4+k3s1" {
		t.Errorf("site-level version = %s", eff.Spec.Kubernetes.Version)
	}
}

func TestResolveIsDeterministic(t *testing.T) {
	t.Parallel()
	s := set(t, fleet)
	first, _ := s.Resolve(asia)
	want, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	r := rand.New(rand.NewPCG(1, 2))
	for range 50 {
		docs := append([]Doc(nil), s.Docs...)
		r.Shuffle(len(docs), func(i, j int) { docs[i], docs[j] = docs[j], docs[i] })
		eff, _ := (&Set{Fleet: s.Fleet, Docs: docs}).Resolve(asia)
		got, _ := json.Marshal(eff)
		if string(got) != string(want) {
			t.Fatalf("different output for a different document order:\n%s\n%s", got, want)
		}
	}
}

func TestResolveProblems(t *testing.T) {
	t.Parallel()
	g := "kind: Global\nmetadata: {fleet: f}\n"
	grp := func(name, prio, body string) string {
		return "kind: Group\nmetadata: {fleet: f, name: " + name + "}\nselector: {matchLabels: {region: asia}}\npriority: " + prio + "\n" + body
	}
	site := "kind: Site\nmetadata: {fleet: f, name: site-0042}\n"
	tests := []struct {
		name  string
		files map[string]string
		want  []string
	}{
		{"lower scope changes a lock", map[string]string{
			"g.yaml": g + "locks: ['os.sysctls[a]', kubernetes, 'labels[blueprint.io/approval]']\nlabels: {blueprint.io/approval: always}\n" +
				"os: {sysctls: {a: {value: '1'}}}\nkubernetes: {distribution: k3s}\n",
			"s.yaml": site + "labels: {blueprint.io/approval: never}\nos: {sysctls: {a: {remove: true}, b: {value: '2'}}}\nkubernetes: {version: v1.33.0}\n",
		}, []string{
			"s.yaml:5:16: os.sysctls.a: locked by g.yaml:4 (os.sysctls.a)",
			"s.yaml:6:14: kubernetes.version: locked by g.yaml:4 (kubernetes)",
			"s.yaml:4:10: labels[blueprint.io/approval]: locked by g.yaml:4 (labels[blueprint.io/approval])",
		}},
		{"lock on something unset", map[string]string{"g.yaml": g + "locks: [cni.type]\n"}, []string{
			"g.yaml:4:9: locks.0: cni.type is not set by this or a more general scope",
		}},
		{"equal-priority groups disagree", map[string]string{
			"a.yaml": grp("a", "5", "kubernetes: {distribution: k3s}\nos: {sysctls: {x: {value: '1'}}, packages: {p: {}}}\n"),
			"b.yaml": grp("b", "5", "kubernetes: {distribution: rke2}\nos: {sysctls: {x: {value: '1'}}, packages: {p: {version: '1'}}}\n"),
			"c.yaml": grp("c", "5", "os: {sysctls: {x: {remove: true}}}\n"),
		}, []string{
			"b.yaml:6:14: kubernetes.distribution: Group b and Group a (both priority 5) set kubernetes.distribution differently; give one a higher priority",
			"c.yaml:6:16: os.sysctls.x: Group c and Group a (both priority 5) set os.sysctls.x differently; give one a higher priority",
			"c.yaml:6:16: os.sysctls.x: Group c and Group b (both priority 5) set os.sysctls.x differently; give one a higher priority",
		}},
		{"a group's lock binds lower groups, not its peers", map[string]string{
			"a.yaml": grp("a", "5", "locks: [kubernetes.distribution]\nkubernetes: {distribution: k3s}\n"),
			"b.yaml": grp("b", "5", "kubernetes: {distribution: k3s}\n"),
			"c.yaml": grp("c", "9", "kubernetes: {distribution: k3s}\n"),
		}, []string{
			"c.yaml:6:14: kubernetes.distribution: locked by a.yaml:6 (kubernetes.distribution)",
		}},
		{"incomplete after merging", map[string]string{
			"g.yaml": g + `firmware:
  H/M: {components: {a: {version: "1"}, b: {class: bmc}, c: {class: nic, version: "2"}}}
os:
  packages: {p: {ensure: absent}}
  sysctls: {s: {}}
  units: {u.service: {}}
  files: {/etc/f: {}}
kubernetes: {version: v1.33.0}
cni: {version: "1"}
operators:
  charts: {cm: {chart: cert-manager}}
  manifests: {crd: {manifest: {apiVersion: v1, kind: ConfigMap, metadata: {name: x, namespace: n}}}}
workloads:
  manifests:
    cm: {manifest: {apiVersion: v1beta1, kind: ConfigMap, metadata: {name: x, namespace: n}}}
    bare: {ignore: [status]}
`,
			"s.yaml": site + "os: {packages: {p: {version: '2'}}}\nfirmware: {H/M: {components: {c: {versions: ['3']}}}}\n",
		}, []string{
			"g.yaml:5:22: firmware[H/M].components.a: needs a class",
			"g.yaml:5:41: firmware[H/M].components.b: needs a version or versions",
			"s.yaml:5:31: firmware[H/M].components.c: has both version and versions after merging; remove the entry and add one with only one of them",
			"s.yaml:4:17: os.packages.p: an absent package has no version",
			"g.yaml:8:13: os.sysctls.s: needs a value",
			"g.yaml:9:11: os.units[u.service]: needs enabled or active",
			"g.yaml:10:11: os.files[/etc/f]: needs a sha256",
			"g.yaml:11:1: kubernetes: needs a distribution",
			"g.yaml:12:1: cni: needs a type",
			"g.yaml:14:12: operators.charts.cm: a chart needs repo, chart and version",
			"g.yaml:19:5: workloads.manifests.bare: needs a manifest with apiVersion, kind and metadata.name",
			"g.yaml:18:5: workloads.manifests.cm: describes the same object as operators.manifests.crd (/ConfigMap/n/x)",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, probs := set(t, tt.files).Resolve(asia)
			if diff := cmp.Diff(tt.want, messages(probs)); diff != "" {
				t.Errorf("problems (-want +got):\n%s", diff)
			}
		})
	}
}

func TestResolveWithoutSources(t *testing.T) {
	t.Parallel()
	tr := true
	s := &Set{Fleet: "f", Docs: []Doc{
		{
			APIVersion: APIVersion, Kind: KindGlobal, Metadata: Metadata{Fleet: "f"}, Locks: []string{"os.units[a.service]"},
			Spec: Spec{OS: &OS{Units: map[string]*Unit{"a.service": {Enabled: &tr}}}},
		},
		{
			APIVersion: APIVersion, Kind: KindSite, Metadata: Metadata{Fleet: "f", Name: "s"},
			Spec: Spec{OS: &OS{Units: map[string]*Unit{"a.service": {Active: &tr}}}},
		},
	}}
	eff, probs := s.Resolve(Target{Site: "s"})
	if got := messages(probs); !cmp.Equal(got, []string{"os.units[a.service].active: locked by Global (os.units[a.service])"}) {
		t.Errorf("problems = %q", got)
	}
	if got := eff.Explain["os.units[a.service].enabled"]; got != (ScopeRef{Scope: "Global"}) {
		t.Errorf("explain = %+v", got)
	}
}

func TestMergeNamed(t *testing.T) {
	t.Parallel()
	a := map[string]any{"name": "a", "v": json.Number("1"), "m": map[string]any{"x": "1"}}
	for _, tt := range []struct {
		name     string
		dst, src any
		want     []any
	}{
		{"not a list before", "x", []any{a}, []any{a}},
		{"unnamed replaces", []any{"x"}, []any{"y"}, []any{"y"}},
		{"empty replaces", []any{a}, []any{}, []any{}},
		{"merge and append", []any{a}, []any{
			map[string]any{"name": "a", "m": map[string]any{"y": "2"}, "l": []any{map[string]any{"name": "n"}}},
			map[string]any{"name": "b"},
		}, []any{
			map[string]any{"name": "a", "v": json.Number("1"), "m": map[string]any{"x": "1", "y": "2"}, "l": []any{map[string]any{"name": "n"}}},
			map[string]any{"name": "b"},
		}},
	} {
		if diff := cmp.Diff(tt.want, mergeNamed(tt.dst, tt.src.([]any))); diff != "" {
			t.Errorf("%s (-want +got):\n%s", tt.name, diff)
		}
	}
	if a["m"].(map[string]any)["y"] != nil {
		t.Error("mergeNamed changed its input")
	}
}

func TestResolveInvariants(t *testing.T) {
	t.Parallel()
	s := set(t, map[string]string{
		"global.yaml": "kind: Global\nmetadata: {fleet: f}\ninvariants:\n" +
			"  no-privileged-pods: {severity: medium, params: {exceptNamespaces: [a, b], other: 1}}\n  secure-boot-enabled: {}\n",
		"site.yaml": "kind: Site\nmetadata: {fleet: f, name: s}\ninvariants:\n" +
			"  no-privileged-pods: {severity: high, params: {exceptNamespaces: [c]}}\n  secure-boot-enabled: {remove: true}\n",
	})
	eff, probs := s.Resolve(Target{Site: "s"})
	if probs.Err() != nil {
		t.Fatalf("Resolve: %v", probs)
	}
	want := map[string]*Invariant{
		"no-privileged-pods": {Severity: "high", Params: map[string]any{"exceptNamespaces": []any{"c"}, "other": float64(1)}},
	}
	if diff := cmp.Diff(want, eff.Spec.Invariants); diff != "" {
		t.Errorf("invariants (-want +got):\n%s", diff)
	}
	if got := eff.Explain["invariants.no-privileged-pods.severity"].Scope; got != "Site s" {
		t.Errorf("severity explained by %q", got)
	}
}
