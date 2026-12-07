package sim

import (
	"encoding/hex"
	"fmt"
	"strconv"

	"github.com/garymackenzie/blueprint/internal/agent/observe"
)

// seedCluster reports the cluster the way the cluster agent does: objects
// as the Kubernetes API returns them, through the agent's watch list
// (observe.DefaultKinds) and its summaries, so kinds, layers and bodies
// match (#114). It reports what desired state for the dev fleet describes
// (examples/desired/dev-fleet): namespaces, the CNI and CSI objects, the
// charts, and workloads whose pods are owned by their ReplicaSets.
func (a *Agent) seedCluster(s *Site) {
	p := s.Profile
	kinds := map[string]observe.Kind{}
	for _, k := range observe.DefaultKinds() {
		kinds[k.Kind] = k
	}
	sum := &observe.Summarizer{State: observe.NewState()}
	report := func(kind, ns, name string, labels, obj map[string]any, owner ...string) {
		meta := map[string]any{
			"name": name, "namespace": ns, "labels": labels, "creationTimestamp": "2026-09-14T08:00:00Z",
			"uid": fmt.Sprintf("%08x-%04x-4%03x-a%03x-%012x", a.rng.Uint32(), a.rng.Uint32()&0xffff, a.rng.Uint32()&0xfff, a.rng.Uint32()&0xfff, a.rng.Uint64()&0xffffffffffff),
		}
		if len(owner) == 2 {
			meta["ownerReferences"] = []any{map[string]any{"apiVersion": "apps/v1", "kind": owner[0], "name": owner[1], "controller": true}}
		}
		if ann, ok := obj["annotations"]; ok { // carried in obj for brevity
			meta["annotations"] = ann
			delete(obj, "annotations")
		}
		obj["metadata"] = meta
		if r, err := kinds[kind].Report(obj); err == nil { // fails only without a name
			sum.Upsert(r)
		}
	}
	ready := []any{map[string]any{"type": "Ready", "status": "True", "reason": "KubeletReady"}}
	for i, n := range s.NodeNames {
		labels := map[string]any{"kubernetes.io/hostname": n, "kubernetes.io/os": "linux"}
		if i == 0 {
			labels["node-role.kubernetes.io/control-plane"] = "true"
		}
		res := map[string]any{"cpu": "8", "memory": "32Gi", "pods": "110"}
		report("Node", "", n, labels, map[string]any{
			"spec": map[string]any{"podCIDR": fmt.Sprintf("10.42.%d.0/24", i)},
			"status": map[string]any{
				"nodeInfo": map[string]any{
					"kubeletVersion": p.K8sVersion, "osImage": p.OS + " " + p.OSVersion, "kernelVersion": p.Kernel,
					"containerRuntimeVersion": "containerd://2.1.4-k3s1", "operatingSystem": "linux",
				},
				"capacity": res, "allocatable": res, "conditions": ready,
			},
		})
	}
	for _, ns := range []string{"cert-manager", "kube-system", "longhorn-system", "retail"} {
		report("Namespace", "", ns, map[string]any{"kubernetes.io/metadata.name": ns}, map[string]any{})
	}
	nodes := len(s.NodeNames)
	scheduled := map[string]any{"desiredNumberScheduled": nodes, "numberReady": nodes, "numberAvailable": nodes}
	report("DaemonSet", "kube-system", "cilium", map[string]any{"k8s-app": "cilium"}, workload("cilium-agent", "quay.io/cilium/cilium:v1.18.2", 0, scheduled))
	report("ConfigMap", "kube-system", "cilium-config", nil, map[string]any{"data": map[string]any{
		"ipam": "kubernetes", "kube-proxy-replacement": "true", "enable-hubble": "true", "routing-mode": "tunnel", "tunnel-protocol": "vxlan",
	}})
	report("DaemonSet", "longhorn-system", "longhorn-manager", map[string]any{"app": "longhorn-manager"},
		workload("longhorn-manager", "longhornio/longhorn-manager:v1.12.0", 0, scheduled))
	report("CSIDriver", "", "driver.longhorn.io", nil, map[string]any{"spec": map[string]any{"attachRequired": true, "podInfoOnMount": true}})
	replicas := strconv.Itoa(min(3, nodes))
	report("StorageClass", "", "longhorn", nil, map[string]any{
		"provisioner": "driver.longhorn.io", "reclaimPolicy": "Delete", "volumeBindingMode": "Immediate", "allowVolumeExpansion": true,
		"parameters": map[string]any{"numberOfReplicas": replicas},
	})
	report("Volume", "longhorn-system", "pvc-inventory-data", nil, map[string]any{
		"spec":   map[string]any{"size": "10737418240", "numberOfReplicas": min(3, nodes), "frontend": "blockdev", "dataLocality": "disabled"},
		"status": map[string]any{"state": "attached", "robustness": "healthy", "currentNodeID": s.NodeNames[0]},
	})
	report("HelmChart", "kube-system", "longhorn", nil, map[string]any{"spec": map[string]any{
		"chart": "longhorn", "version": "1.12.0", "repo": "https://charts.longhorn.io", "targetNamespace": "longhorn-system",
	}})
	report("HelmChart", "kube-system", "cert-manager", nil, map[string]any{"spec": map[string]any{
		"chart": "cert-manager", "version": "v1.19.1", "repo": "https://charts.jetstack.io", "targetNamespace": "cert-manager",
	}})
	for _, app := range []string{"pos", "inventory", "telemetry"} {
		// Every site runs the same build: digests are fleet-wide.
		image := "registry.example.com/retail/" + app + "@sha256:" + hex.EncodeToString(digest("image", app))
		labels := map[string]any{"app": app}
		dep := workload(app, image, 2, map[string]any{"replicas": 2, "readyReplicas": 2, "availableReplicas": 2})
		dep["annotations"] = map[string]any{"retail.example.com/release-notes": "Spring release: faster receipts"}
		report("Deployment", "retail", app, labels, dep)
		for i := range 2 {
			report("Pod", "retail", fmt.Sprintf("%s-%d", app, i), labels, map[string]any{
				"spec": map[string]any{"nodeName": s.NodeNames[i%nodes], "containers": []any{map[string]any{"name": app, "image": image}}},
				"status": map[string]any{
					"phase": "Running", "qosClass": "Burstable", "conditions": ready,
					"containerStatuses": []any{map[string]any{
						"name": app, "image": image, "ready": true, "started": true, "restartCount": 0, "state": map[string]any{"running": map[string]any{}},
					}},
				},
			}, "ReplicaSet", app+"-7c9d8f")
		}
	}
	// The watch coverage (ADR-0026): everything watched but OLM, which
	// simulated clusters don't run.
	var coverage []observe.KindCoverage
	for _, k := range observe.DefaultKinds() {
		state := observe.CoverageWatched
		if k.Group == "operators.coreos.com" {
			state = observe.CoverageAbsent
		}
		coverage = append(coverage, k.Coverage(state))
	}
	if r, err := observe.StatusResource(coverage); err == nil { // plain strings: can't fail
		sum.Upsert(r)
	}
	for _, r := range sum.State.Resources(nil) {
		a.store(r)
	}
}

// workload is a DaemonSet (replicas 0: none) or Deployment with one container.
func workload(container, image string, replicas int, status map[string]any) map[string]any {
	spec := map[string]any{"template": map[string]any{
		"metadata": map[string]any{"labels": map[string]any{"app": container}},
		"spec":     map[string]any{"containers": []any{map[string]any{"name": container, "image": image}}},
	}}
	if replicas > 0 {
		spec["replicas"] = replicas
	}
	return map[string]any{"spec": spec, "status": status}
}
