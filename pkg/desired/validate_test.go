package desired

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func mustParse(t *testing.T, file, src string) []Doc {
	t.Helper()
	docs, probs := Parse(file, []byte(src))
	if probs.Err() != nil {
		t.Fatalf("parse: %v", probs)
	}
	return docs
}

func messages(ps ValidationErrors) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.Error()
	}
	return out
}

func TestValidateAcceptsAFullDocument(t *testing.T) {
	t.Parallel()
	d := mustParse(t, "g.yaml", header+`kind: Group
metadata: {fleet: retail, name: asia}
selector: {matchLabels: {region: asia}, matchExpressions: [{key: hw, operator: Exists}]}
priority: 10
labels: {blueprint.io/approval: rarely, blueprint.io/maintenance-window: "sat,sun 01:00-05:00 Asia/Tokyo", team: ops}
locks: ["os.sysctls[net.ipv4.ip_forward]", "labels[blueprint.io/approval]"]
firmware:
  HPE/ProLiant DL360 Gen11:
    components: {rom: {class: bios, match: "System ROM*", versions: [a, b]}, old: {remove: true}}
    bios: {secureBoot: true, virtualization: {iommu: true}}
  Dell/R660: {remove: true}
os:
  release: {id: sle-micro, versionId: "6.1"}
  kernel: {args: [quiet]}
  packages: {chrony: {}, telnet: {ensure: absent}, tcpdump: {version: ">= 4.99"}, kernel-default: {version: 6.4.0-150600.23.25.1}}
  sysctls: {net.ipv4.ip_forward: {value: "1"}, vm.swappiness: {remove: true}}
  units: {chronyd.service: {enabled: true, active: true}}
  files: {/etc/chrony.conf: {sha256: 0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef}}
kubernetes: {distribution: k3s, version: ">= v1.33.0", config: {cni: none}}
cni: {type: cilium, version: 1.18.2, config: {enable-ipv6: "false"}}
csi: {longhorn: {version: 1.12.0, settings: {default-replica-count: 2}}}
operators:
  charts: {cert-manager: {repo: https://charts.jetstack.io, chart: cert-manager, version: v1.19.1, namespace: cert-manager}}
workloads:
  manifests: {api: {manifest: {apiVersion: apps/v1, kind: Deployment, metadata: {name: api}}, ignore: [spec.replicas]}}
  namespaces: {pos: {exclusive: true}}
invariants: {secure-boot-enabled: {}, no-privileged-pods: {params: {exceptNamespaces: [kube-system]}}}
`)
	if probs := d[0].Validate(); probs.Err() != nil {
		t.Fatalf("unexpected problems:\n%v", probs)
	}
}

func TestValidateProblems(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, src string
		want      []string
	}{
		{"scope", "kind: Pod\nmetadata: {fleet: Retail, site: x}\nselector: {matchLabels: {a: b}}\npriority: 3\n", []string{
			"f.yaml:3:12: metadata.fleet: want a DNS label",
			"f.yaml:2:1: kind: want Global, Group, Site or Cluster",
			"f.yaml:3:27: metadata.site: only a Cluster document names a site",
			"f.yaml:4:1: selector: only a Group has a selector",
			"f.yaml:5:1: priority: only a Group has a priority",
		}},
		{"global and cluster names", "kind: Global\nmetadata: {fleet: f, name: x}\n---\n" + header + "kind: Cluster\nmetadata: {fleet: f, name: c}\n", []string{
			"f.yaml:3:22: metadata.name: a Global document has no name",
			"f.yaml:7:1: metadata.site: want the cluster's site, a DNS label",
		}},
		{"group selector", "kind: Group\nmetadata: {fleet: f, name: g}\n", []string{"f.yaml:1:1: selector: a Group needs a selector"}},
		{"empty selector", "kind: Group\nmetadata: {fleet: f, name: g}\nselector: {}\n", []string{
			"f.yaml:4:1: selector: an empty selector matches nothing; use the Global document for every site",
		}},
		{"selector expressions", "kind: Group\nmetadata: {fleet: f, name: g}\nselector:\n  matchLabels: {-x: y}\n  matchExpressions:\n" +
			"  - {key: a, operator: In}\n  - {key: b, operator: Exists, values: [c]}\n  - {key: c, operator: Like}\n  - {key: '', operator: In}\n", []string{
			"f.yaml:5:17: selector.matchLabels.-x: label keys are 1-63 letters, digits and ._/-",
			"f.yaml:7:5: selector.matchExpressions.0.values: In needs values",
			"f.yaml:8:32: selector.matchExpressions.1.values: Exists takes no values",
			"f.yaml:9:14: selector.matchExpressions.2.operator: want In, NotIn, Exists or DoesNotExist",
			"f.yaml:10:6: selector.matchExpressions.3.key: label keys are 1-63 letters, digits and ._/-",
		}},
		{"labels", "kind: Global\nmetadata: {fleet: f}\nlabels:\n  blueprint.io/approval: sometimes\n  blueprint.io/owner: me\n" +
			"  blueprint.io/maintenance-window: 'sat 01:00-01:00 UTC'\n  _x: y\n  long: " + strings.Repeat("v", 257) + "\n", []string{
			"f.yaml:8:3: labels._x: label keys are 1-63 letters, digits and ._/-",
			"f.yaml:5:3: labels[blueprint.io/approval]: want one of always, usually, rarely, never",
			`f.yaml:7:3: labels[blueprint.io/maintenance-window]: maintenance window "sat 01:00-01:00 UTC": starts when it ends`,
			"f.yaml:6:3: labels[blueprint.io/owner]: unknown label; blueprint.io/* is reserved for blueprint.io/approval and blueprint.io/maintenance-window",
			"f.yaml:9:3: labels.long: label values are at most 256 characters",
		}},
		{"locks", "kind: Global\nmetadata: {fleet: f}\nlocks: [os.sysctls.a.b, 'os[', spec.x, os.sysctls.a.b]\n", []string{
			`f.yaml:4:25: locks.1: malformed path "os[": unclosed or empty [ ]`,
			"f.yaml:4:32: locks.2: a lock starts with one of labels, firmware, os, kubernetes, cni, csi, operators, workloads, invariants",
			"f.yaml:4:40: locks.3: duplicate lock",
		}},
		{"remove sets nothing else", "kind: Global\nmetadata: {fleet: f}\nos: {packages: {a: {remove: true, ensure: absent}}}\n" +
			"firmware: {H/M: {remove: true, bios: {}}}\ninvariants: {x: {remove: true, params: {a: 1}}}\n", []string{
			"f.yaml:5:12: firmware[H/M]: an entry with remove: true sets nothing else",
			"f.yaml:4:17: os.packages.a: an entry with remove: true sets nothing else",
			"f.yaml:6:14: invariants.x: an entry with remove: true sets nothing else",
		}},
		{"firmware", "kind: Global\nmetadata: {fleet: f}\nfirmware:\n  HPE: {components: {a: {class: gpu, match: '[', version: x, versions: [y]}}}\n", []string{
			`f.yaml:5:3: firmware.HPE: key a baseline by "vendor/model", e.g. "HPE/ProLiant DL360 Gen11"`,
			"f.yaml:5:26: firmware.HPE.components.a.class: want one of bios, bmc, cpld, drive, nic, other, psu, storage-controller",
			"f.yaml:5:38: firmware.HPE.components.a.match: malformed glob",
			"f.yaml:5:22: firmware.HPE.components.a: set version or versions, not both",
		}},
		{"os", "kind: Global\nmetadata: {fleet: f}\nos:\n  packages: {'a b': {}, c: {ensure: gone, version: '< 2'}, d: {ensure: absent, version: '1'}}\n" +
			"  sysctls: {' x': {value: '1'}}\n  units: {sshd: {enabled: true}}\n  files: {etc/x: {}, /etc/../x: {}, /etc/y: {sha256: ABC}}\n", []string{
			"f.yaml:5:14: os.packages[a b]: not a package name",
			"f.yaml:5:29: os.packages.c.ensure: want one of present, absent",
			`f.yaml:5:43: os.packages.c.version: want "VERSION" or ">= VERSION"`,
			"f.yaml:5:60: os.packages.d: an absent package has no version",
			"f.yaml:6:13: os.sysctls[ x]: not a sysctl key",
			`f.yaml:7:11: os.units.sshd: want a unit name with its type, e.g. "chronyd.service"`,
			"f.yaml:8:22: os.files[/etc/../x]: want a clean absolute path",
			"f.yaml:8:46: os.files[/etc/y].sha256: want 64 lowercase hex digits",
			"f.yaml:8:11: os.files[etc/x]: want a clean absolute path",
		}},
		{"kubernetes, cni and csi", "kind: Global\nmetadata: {fleet: f}\nkubernetes: {distribution: k8s, version: 1.33}\n" +
			"cni: {type: weave, version: 'v 1'}\ncsi: {Longhorn: {version: '!'}}\n", []string{
			"f.yaml:4:14: kubernetes.distribution: want one of k3s, rke2",
			`f.yaml:4:33: kubernetes.version: want a version like "v1.33.4+rke2r1" or ">= v1.33.0"`,
			"f.yaml:5:7: cni.type: want one of calico, canal, cilium, flannel",
			"f.yaml:5:20: cni.version: want a version",
			"f.yaml:6:7: csi.Longhorn: want a DNS label",
			"f.yaml:6:18: csi.Longhorn.version: want a version",
		}},
		{"apps", "kind: Global\nmetadata: {fleet: f}\noperators: {charts: {Cert: {namespace: X}}}\n" +
			"workloads:\n  manifests: {a: {manifest: {kind: Pod}, ignore: ['spec..x']}}\n  namespaces: {Pos: {}}\ninvariants: {Bad: {}}\n", []string{
			"f.yaml:4:22: operators.charts.Cert: release names are DNS labels",
			"f.yaml:4:29: operators.charts.Cert.namespace: want a DNS label",
			`f.yaml:6:51: workloads.manifests.a.ignore.0: want a field path like "spec.replicas"`,
			"f.yaml:7:16: workloads.namespaces.Pos: want a DNS label",
			"f.yaml:8:14: invariants.Bad: invariant names are DNS labels",
		}},
		{"invariant severity", "kind: Global\nmetadata: {fleet: f}\ninvariants: {a: {severity: urgent}, b: {severity: low}}\n", []string{
			"f.yaml:4:18: invariants.a.severity: want one of critical, high, medium, low",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var got []string
			for _, d := range mustParse(t, "f.yaml", header+tt.src) {
				got = append(got, messages(d.Validate())...)
			}
			if diff := cmp.Diff(tt.want, got); diff != "" {
				t.Errorf("problems (-want +got):\n%s", diff)
			}
		})
	}
}

func TestValidateUnparsedDocument(t *testing.T) {
	t.Parallel()
	d := Doc{Kind: KindSite, Metadata: Metadata{Fleet: "f", Name: "s"}}
	if got := messages(d.Validate()); !cmp.Equal(got, []string{`apiVersion: want "desired.blueprint.dev/v1alpha1"`}) {
		t.Errorf("got %q", got)
	}
}

func TestNewSet(t *testing.T) {
	t.Parallel()
	docs := mustParse(t, "a.yaml", header+"kind: Global\nmetadata: {fleet: f}\n---\n"+header+"kind: Site\nmetadata: {fleet: f, name: s}\n---\n"+
		header+"kind: Site\nmetadata: {fleet: f, name: s}\n---\n"+header+"kind: Cluster\nmetadata: {fleet: g, name: c, site: s}\n---\n"+
		header+"kind: Global\nmetadata: {fleet: f}\npriority: 1\n")
	s, probs := NewSet(docs)
	want := []string{
		"a.yaml:11:1: metadata: a second document for Site s (the first is a.yaml:5)",
		`a.yaml:15:12: metadata.fleet: every document must be for fleet "f"`,
		"a.yaml:20:1: priority: only a Group has a priority",
		"a.yaml:19:1: metadata: a second document for Global (the first is a.yaml:1)",
	}
	if diff := cmp.Diff(want, messages(probs)); diff != "" {
		t.Errorf("problems (-want +got):\n%s", diff)
	}
	if s.Fleet != "f" || len(s.Docs) != 5 {
		t.Errorf("set = %q with %d docs", s.Fleet, len(s.Docs))
	}
	d := Doc{Kind: KindCluster, Metadata: Metadata{Site: "s", Name: "c"}}
	if got := where(&d); got != "Cluster s/c" {
		t.Errorf("where = %q", got)
	}
}

// checker is a fake invariant library: it knows "known" and rejects a
// param named "bad".
type checker struct{}

func (checker) CheckInvariant(name string, params map[string]any) error {
	if name != "known" {
		return fmt.Errorf("unknown invariant %q", name)
	}
	if _, bad := params["bad"]; bad {
		return errors.New(`params: unknown field "bad"`)
	}
	return nil
}

func TestCheckInvariants(t *testing.T) {
	t.Parallel()
	docs := mustParse(t, "a.yaml", header+"kind: Global\nmetadata: {fleet: f}\ninvariants:\n  known: {params: {ok: 1}}\n  other: {}\n---\n"+
		header+"kind: Site\nmetadata: {fleet: f, name: s}\ninvariants:\n  known: {params: {bad: 1}}\n  gone: {remove: true}\n")
	s, probs := NewSet(docs)
	if probs.Err() != nil {
		t.Fatalf("NewSet: %v", probs)
	}
	want := []string{
		`a.yaml:6:3: invariants.other: unknown invariant "other"`,
		`a.yaml:12:3: invariants.known: params: unknown field "bad"`,
	}
	if diff := cmp.Diff(want, messages(s.CheckInvariants(checker{}))); diff != "" {
		t.Errorf("problems (-want +got):\n%s", diff)
	}
}
