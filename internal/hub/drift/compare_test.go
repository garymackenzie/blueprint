package drift

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/garymackenzie/blueprint/internal/agent/fwinv"
	"github.com/garymackenzie/blueprint/internal/agent/observe"
	"github.com/garymackenzie/blueprint/internal/agent/osinv"
	"github.com/garymackenzie/blueprint/internal/hub/invariants"
	"github.com/garymackenzie/blueprint/internal/hub/render"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

var update = flag.Bool("update", false, "rewrite testdata/golden")

func runCompare(t testing.TB, st render.Stored, f *fleet) *Report {
	t.Helper()
	r, err := Compare(context.Background(), Input{Target: retail, Render: st, View: f.view()})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// totals sums the layer summaries.
func totals(r *Report) LayerSummary {
	var s LayerSummary
	for _, l := range r.Layers {
		s.InSync += l.InSync
		s.Drifted += l.Drifted
		s.Missing += l.Missing
		s.Unexpected += l.Unexpected
		s.Unknown += l.Unknown
		s.Unchecked += l.Unchecked
	}
	return s
}

// A fleet built by the agents' own code, in sync with the renderer's
// golden render, has no drift and nothing unknown.
func TestCleanRetailClusterHasNoDrift(t *testing.T) {
	t.Parallel()
	r := runCompare(t, retailRender(t), retailFleet(t))
	if len(r.Entries) != 0 {
		raw, _ := json.MarshalIndent(r.Entries, "", "  ")
		t.Fatalf("entries on a clean cluster:\n%s", raw)
	}
	// 6 cluster items, 9 OS and Kubernetes items on each of 2 nodes, and
	// the Dell's 2 and the HPE's 3 firmware items.
	want := LayerSummary{InSync: 6 + 2*9 + 2 + 3, Unchecked: 2}
	if diff := cmp.Diff(want, totals(r)); diff != "" {
		t.Errorf("totals (-want +got):\n%s", diff)
	}
	if len(r.Invariants) != 2 || r.Stale {
		t.Errorf("%d invariant results, stale %v; want the render's 2, not stale", len(r.Invariants), r.Stale)
	}
	for _, res := range r.Invariants {
		if res.Status != invariants.StatusPass {
			t.Errorf("invariant %s: %s (%s)", res.Rule, res.Status, res.Reason)
		}
	}
}

func TestSeverityRank(t *testing.T) {
	t.Parallel()
	got := []int{
		severityRank(invariants.SeverityCritical), severityRank(invariants.SeverityHigh),
		severityRank(invariants.SeverityMedium), severityRank(invariants.SeverityLow), severityRank("odd"),
	}
	if !slices.IsSorted(got) || got[0] != 0 || got[4] != 4 {
		t.Errorf("ranks %v", got)
	}
}

// Every state and every reason, against golden reports.
func TestCompareGolden(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		render func(*render.Rendered)
		fleet  func(*fleet)
	}{
		{name: "clean"},
		{
			name: "drift",
			fleet: func(f *fleet) {
				f.edit(clusterID, "DaemonSet", "kube-system", "cilium", func(b map[string]any) {
					b["spec"].(map[string]any)["template"] = podTemplate([2]string{"cilium-agent", "quay.io/cilium/cilium:v1.17.6"})
				})
				f.edit(clusterID, "Deployment", "pos", "pos-api", func(b map[string]any) {
					b["spec"].(map[string]any)["replicas"] = 1
				})
				f.drop(clusterID, "HelmChart", "kube-system", "cert-manager")
				f.kube(obj("apps/v1", "Deployment", "pos", "debug-shell", nil))
				dell := retailOS()
				dell.Packages = dell.Packages[1:] // chrony removed
				dell.Sysctls[2].Configured = "60"
				f.node(dellNode, &dell, &fwinv.Report{
					Status:     fwinv.Status{State: "available", Vendor: "DELL", Model: "PowerEdge R660"},
					Components: []fwinv.Component{{Key: "bios", Class: "bios", Name: "BIOS", Version: "2.3.1"}},
					BIOS:       &fwinv.BIOS{BootMode: "Legacy"},
				})
				hpe := retailOS()
				hpe.Packages = append(hpe.Packages, osinv.Package{Name: "telnet", Versions: []string{"1.2-1.1.x86_64"}})
				hpe.Packages[1].Versions = []string{"9.3p2-1.1.x86_64"}
				hpe.Kubernetes[0].Version = "v1.32.8+rke2r1"
				f.node(hpeNode, &hpe, &fwinv.Report{
					Status:     fwinv.Status{State: "available", Vendor: "HPE", Model: "ProLiant DL360 Gen11"},
					Components: []fwinv.Component{{Key: "rom", Class: "bios", Name: "System ROM", Version: "U54 v2.42 (03/12/2026)"}},
				})
			},
		},
		{
			name: "invariants and a stale agent",
			fleet: func(f *fleet) {
				pod := obj("v1", "Pod", "pos", "pos-api-6d4b-x2x9q", map[string]any{"spec": map[string]any{"containers": []any{
					map[string]any{"name": "api", "image": "x:1", "securityContext": map[string]any{"privileged": true}},
				}}})
				pod["metadata"].(map[string]any)["ownerReferences"] = []any{map[string]any{"kind": "ReplicaSet", "name": "pos-api-6d4b"}}
				f.kube(pod)
				f.edit(dellNode, "BIOSSettings", "", "bios", func(b map[string]any) {
					b["secureBoot"] = map[string]any{"enabled": false}
				})
				f.agents[hpeNode].Stale = true
			},
		},
		{
			name:  "no agents",
			fleet: func(f *fleet) { *f = *newFleet(f.t) },
		},
		{
			name: "not synced",
			fleet: func(f *fleet) {
				f.agents[clusterID].Synced = false
				f.agents[dellNode].Synced = false
			},
		},
		{
			name: "unreadable sections",
			fleet: func(f *fleet) {
				dell := retailOS()
				dell.Packages = nil
				dell.Unavailable = map[string]string{"packages": "rpm database locked"}
				f.node(dellNode, &dell, &fwinv.Report{Status: fwinv.Status{State: "not-available", Reason: "no-host-interface"}})
				hpe := retailOS()
				f.node(hpeNode, &hpe, &fwinv.Report{
					Status: fwinv.Status{
						State: "degraded", Vendor: "HPE", Model: "ProLiant DL360 Gen11",
						Unavailable: map[string]string{"firmwareInventory": "403", "bios": "timeout"},
					},
				})
			},
		},
		{
			name: "missing summaries",
			fleet: func(f *fleet) {
				hpe := retailOS()
				f.node(hpeNode, &hpe, nil)
				f.drop(hpeNode, "OSRelease", "", "os")
				f.put(dellNode, osinv.APIVersion, "FirmwareStatus", "", "firmware", json.RawMessage(`[]`))
				f.put(dellNode, osinv.APIVersion, "OSRelease", "", "os", json.RawMessage(`"x"`))
			},
		},
		{
			name: "watch coverage",
			fleet: func(f *fleet) {
				f.coverage(map[string]string{
					"HelmChart": observe.CoverageExcluded, "CSIDriver": observe.CoverageUnavailable, "Namespace": "",
				})
				f.drop(clusterID, "HelmChart", "kube-system", "cert-manager")
				f.drop(clusterID, "CSIDriver", "", "driver.longhorn.io")
				f.drop(clusterID, "Namespace", "", "pos")
				// A malformed report is unknown, not drift.
				f.put(clusterID, "apps/v1", "Deployment", "pos", "pos-api", json.RawMessage(`{"spec":`))
			},
		},
		{
			name: "no coverage",
			fleet: func(f *fleet) {
				f.drop(clusterID, observe.StatusKind, "", observe.StatusName)
				f.drop(clusterID, "Namespace", "", "pos")
			},
		},
		{
			name: "files and checklist",
			render: func(b *render.Rendered) {
				file := func(path, sum string) render.Item {
					return render.Item{
						Key: render.Key{Group: render.NodeGroup, Kind: "ManagedFile", Name: path}, Nodes: render.OnEachNode,
						Layer: desired.LayerOS, Ensure: desired.EnsurePresent, From: "os.files[" + path + "]",
						Expect: []render.Expect{{Path: "sha256", Op: render.OpEqual, Value: json.RawMessage(`"` + sum + `"`), From: "os.files[" + path + "].sha256"}},
					}
				}
				b.Items = append(b.Items,
					file("/etc/chrony.conf", chronyConf),
					file("/etc/rancher/rke2/config.yaml", chronyConf),
					file("/etc/hosts", chronyConf),
					render.Item{
						Key: render.Key{Kind: "ConfigMap", Namespace: "pos", Name: "pos-config"}, Layer: desired.LayerWorkloads,
						Ensure: desired.EnsurePresent, From: "workloads.manifests.pos-config", NotReported: "the cluster agent reports ConfigMaps by name only",
					},
				)
				it := findItem(t, b, "Deployment", "pos-api")
				it.Expect = append(it.Expect, render.Expect{Path: "spec.replicas", Op: "nonsense", Value: json.RawMessage(`2`), From: "workloads.manifests.pos-api.spec.replicas"})
				it.Ignore = []string{"spec.template.spec.containers[name=log-shipper].image"}
			},
			fleet: func(f *fleet) {
				f.edit(clusterID, "Deployment", "pos", "pos-api", func(b map[string]any) {
					b["spec"].(map[string]any)["template"] = podTemplate([2]string{"api", "registry.example/pos-api:4.2.0"}, [2]string{"log-shipper", "x:9"})
				})
				f.put(dellNode, osinv.APIVersion, "ManagedFile", "", "/etc/rancher/rke2/config.yaml", json.RawMessage(`{"path":"/etc/rancher/rke2/config.yaml","hmac":"abc"}`))
				f.put(hpeNode, osinv.APIVersion, "ManagedFile", "", "/etc/rancher/rke2/config.yaml", json.RawMessage(`{"path":"/etc/rancher/rke2/config.yaml","error":"permission denied"}`))
				f.drop(hpeNode, "ManagedFile", "", "/etc/chrony.conf")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			st, f := retailRender(t), retailFleet(t)
			if tt.render != nil {
				st = withBody(t, st, tt.render)
			}
			if tt.fleet != nil {
				tt.fleet(f)
			}
			got, err := json.MarshalIndent(runCompare(t, st, f), "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, '\n')
			file := filepath.Join("testdata", "golden", strings.ReplaceAll(tt.name, " ", "-")+".json")
			if *update {
				if mkErr := os.MkdirAll(filepath.Dir(file), 0o755); mkErr != nil {
					t.Fatal(mkErr)
				}
				if wErr := os.WriteFile(file, got, 0o600); wErr != nil {
					t.Fatal(wErr)
				}
			}
			want, err := os.ReadFile(file)
			if err != nil {
				t.Fatalf("%v (run with -update)", err)
			}
			if diff := cmp.Diff(string(want), string(got)); diff != "" {
				t.Errorf("report differs from %s (-want +got):\n%s", file, diff)
			}
		})
	}
}

// The same input gives the same bytes, in whatever order items and
// objects arrive.
func TestCompareIsDeterministic(t *testing.T) {
	t.Parallel()
	f := retailFleet(t)
	f.drop(clusterID, "HelmChart", "kube-system", "cert-manager")
	f.agents[hpeNode].Synced = false
	st := retailRender(t)
	_, want, err := runCompare(t, st, f).Encode()
	if err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewPCG(1, 2))
	for i := range 20 {
		shuffled := withBody(t, st, func(b *render.Rendered) {
			rng.Shuffle(len(b.Items), func(i, j int) { b.Items[i], b.Items[j] = b.Items[j], b.Items[i] })
		})
		shuffled.Digest = st.Digest // the same checklist
		_, got, err := runCompare(t, shuffled, f).Encode()
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("run %d: digest %s, want %s", i, got, want)
		}
	}
}

// A prepared checklist gives the same report as none, and one of another
// render is not used.
func TestCompareWithAPreparedChecklist(t *testing.T) {
	t.Parallel()
	st, f := retailRender(t), retailFleet(t)
	f.drop(clusterID, "Namespace", "", "pos")
	_, want, err := runCompare(t, st, f).Encode()
	if err != nil {
		t.Fatal(err)
	}
	list, err := Prepare(st)
	if err != nil || list.Digest() != st.Digest {
		t.Fatalf("Prepare: %v, digest %s", err, list.Digest())
	}
	other, err := Prepare(withBody(t, st, func(b *render.Rendered) { b.Items = nil }))
	if err != nil {
		t.Fatal(err)
	}
	for name, l := range map[string]*Checklist{"same render": list, "another render": other} {
		r, err := Compare(context.Background(), Input{Target: retail, Render: st, View: f.view(), Checklist: l})
		if err != nil {
			t.Fatal(err)
		}
		if _, got, _ := r.Encode(); got != want {
			t.Errorf("%s: digest %s, want %s", name, got, want)
		}
	}
}

func TestCompareRefusesWhatItCantCompare(t *testing.T) {
	t.Parallel()
	invalid := retailRender(t)
	invalid.Status, invalid.Body = render.StatusInvalid, nil
	garbled := retailRender(t)
	garbled.Body = json.RawMessage(`{"items":7}`)
	for name, st := range map[string]render.Stored{"invalid": invalid, "garbled": garbled} {
		if _, err := Compare(context.Background(), Input{Target: retail, Render: st, View: newFleet(t).view()}); !errors.Is(err, ErrNotComparable) {
			t.Errorf("%s: err = %v, want ErrNotComparable", name, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Compare(ctx, Input{Target: retail, Render: retailRender(t), View: retailFleet(t).view()}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: err = %v", err)
	}
}

// A report keeps the worst MaxEntries entries and counts the rest; drift
// sorts before unknowns, so the cap never hides it.
func TestCompareCapsEntries(t *testing.T) {
	t.Parallel()
	st := withBody(t, retailRender(t), func(b *render.Rendered) {
		for i := range MaxEntries + 10 {
			b.Items = append(b.Items, render.Item{
				Key:   render.Key{Kind: "ConfigMap", Namespace: "pos", Name: fmt.Sprintf("cm-%04d", i)},
				Layer: desired.LayerWorkloads, Ensure: desired.EnsurePresent, From: "workloads",
			})
		}
	})
	f := retailFleet(t)
	f.edit(clusterID, "Deployment", "pos", "pos-api", func(b map[string]any) { b["spec"].(map[string]any)["replicas"] = 3 })
	r := runCompare(t, st, f)
	if len(r.Entries) != MaxEntries || r.Truncated != 11 {
		t.Fatalf("%d entries, %d truncated; want %d, 11", len(r.Entries), r.Truncated, MaxEntries)
	}
	if r.Entries[0].Resource.Name != "pos-api" || r.Entries[0].State != Drifted {
		t.Errorf("first entry %+v, want pos-api drifted", r.Entries[0])
	}
	if got := totals(r); got.Missing != MaxEntries+10 || got.Drifted != 1 {
		t.Errorf("totals %+v: counts must cover every item", got)
	}
}

// The files the drift engine trusts node agents to report are the files
// they do report.
func TestReportedFilesAreTheAgentsManagedPaths(t *testing.T) {
	t.Parallel()
	var want []string
	for _, p := range osinv.DefaultManagedPaths {
		want = append(want, "/"+p)
	}
	if diff := cmp.Diff(want, reportedFiles); diff != "" {
		t.Errorf("reportedFiles (-agent +drift):\n%s", diff)
	}
	if observe.StatusKind != statusKind || observe.StatusName != statusName {
		t.Errorf("ClusterAgentStatus naming differs from the agent's")
	}
}

func TestEncodeDigest(t *testing.T) {
	t.Parallel()
	r := runCompare(t, retailRender(t), retailFleet(t))
	raw, d1, err := r.Encode()
	if err != nil {
		t.Fatal(err)
	}
	var back Report
	if uErr := json.Unmarshal(raw, &back); uErr != nil {
		t.Fatal(err)
	}
	raw2, d2, err := back.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if d1 != d2 || !bytes.Equal(raw, raw2) || len(d1) != 64 {
		t.Errorf("digest %s then %s after a round trip", d1, d2)
	}
	r.Entries = append(r.Entries, Entry{State: Missing})
	if _, d3, _ := r.Encode(); d3 == d1 {
		t.Error("a different report has the same digest")
	}
}

// BenchmarkCompare is ADR-0026's scale case: a 5-node cluster with about
// 300 checklist items and 2000 reported objects, some drifted. The target
// is at most 2 ms per comparison.
func BenchmarkCompare(b *testing.B) {
	const deployments, sysctls, pods = 250, 50, 1450
	nodes := []string{}
	for i := range 5 {
		nodes = append(nodes, fmt.Sprintf("%s/node-%d", clusterID, i))
	}
	f := newFleet(b)
	f.agent(clusterID, invariants.ModeCluster)
	f.coverage(nil)
	var items []render.Item
	for i := range deployments {
		name := fmt.Sprintf("app-%03d", i)
		image := fmt.Sprintf("registry.example/%s:1.%d", name, i%7)
		items = append(items, render.Item{
			Key:   render.Key{Group: "apps", Kind: "Deployment", Namespace: "shop", Name: name},
			Layer: desired.LayerWorkloads, Ensure: desired.EnsurePresent, From: "workloads.manifests." + name,
			Expect: []render.Expect{
				{Path: "spec.replicas", Op: render.OpEqual, Value: json.RawMessage(`2`)},
				{Path: "spec.template.spec.containers[name=app].image", Op: render.OpEqual, Value: json.RawMessage(`"` + image + `"`)},
				{Path: "spec.template.spec.containers[name=app].resources", Op: render.OpEqual, Value: json.RawMessage(`{"limits":{"memory":"256Mi"}}`)},
			},
		})
		memory := "256Mi"
		if i%10 == 0 {
			image += "-old" // drifted
		}
		if i%10 == 1 {
			memory = "0.25Gi" // the same, written differently
		}
		f.kube(obj("apps/v1", "Deployment", "shop", name, map[string]any{"spec": map[string]any{
			"replicas": 2, "template": map[string]any{"spec": map[string]any{"containers": []any{
				map[string]any{"name": "app", "image": image, "resources": map[string]any{"limits": map[string]any{"memory": memory}}},
			}}},
		}}))
	}
	for i := range pods {
		p := obj("v1", "Pod", "shop", fmt.Sprintf("app-%03d-%d", i%deployments, i), map[string]any{"spec": podTemplate([2]string{"app", "x:1"})["spec"]})
		p["metadata"].(map[string]any)["ownerReferences"] = []any{map[string]any{"kind": "ReplicaSet", "name": "rs"}}
		f.kube(p)
	}
	inv := retailOS()
	for i := range sysctls {
		key := fmt.Sprintf("net.core.k%02d", i)
		items = append(items, render.Item{
			Key: render.Key{Group: render.NodeGroup, Kind: "Sysctl", Name: key}, Nodes: render.OnEachNode,
			Layer: desired.LayerOS, Ensure: desired.EnsurePresent, From: "os.sysctls[" + key + "]",
			Expect: []render.Expect{{Path: "configured", Op: render.OpEqual, Value: json.RawMessage(`"1"`)}},
		})
		inv.Sysctls = append(inv.Sysctls, osinv.Sysctl{Key: key, Configured: "1"})
	}
	for _, n := range nodes {
		f.agent(n, invariants.ModeNode)
		f.node(n, &inv, nil)
	}
	// The drift checks alone, then with the retail invariants, which
	// decode every Pod (ADR-0025's engine, measured separately).
	st := withBody(b, retailRender(b), func(r *render.Rendered) {
		r.Items, r.ExclusiveNamespaces, r.Invariants = items, []string{"shop"}, nil
	})
	withInvariants := withBody(b, retailRender(b), func(r *render.Rendered) {
		r.Items, r.ExclusiveNamespaces = items, []string{"shop"}
	})
	if n := len(f.objects); n < 2000 {
		b.Fatalf("%d objects", n)
	}
	view := f.view()
	for _, bc := range []struct {
		name    string
		st      render.Stored
		prepare bool
	}{{"prepared", st, true}, {"preparing", st, false}, {"prepared with invariants", withInvariants, true}} {
		in := Input{Target: retail, Render: bc.st, View: view}
		if bc.prepare {
			list, err := Prepare(bc.st)
			if err != nil {
				b.Fatal(err)
			}
			in.Checklist = list
		}
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := Compare(context.Background(), in); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
