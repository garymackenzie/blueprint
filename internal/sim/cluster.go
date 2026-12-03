package sim

import (
	"fmt"
	"strconv"

	"github.com/garymackenzie/blueprint/internal/agent/observe"
)

// seedCluster reports the cluster the way the cluster agent does: objects
// as the Kubernetes API returns them, through the agent's watch list
// (observe.DefaultKinds) and its summaries, so kinds, layers and bodies
// match (#114).
func (a *Agent) seedCluster(s *Site) {
	p := s.Profile
	kinds := map[string]observe.Kind{}
	for _, k := range observe.DefaultKinds() {
		kinds[k.Kind] = k
	}
	sum := &observe.Summarizer{State: observe.NewState()}
	report := func(kind, ns, name string, labels, obj map[string]any) {
		obj["metadata"] = map[string]any{
			"name": name, "namespace": ns, "labels": labels, "creationTimestamp": "2026-09-14T08:00:00Z",
			"uid": fmt.Sprintf("%08x-%04x-4%03x-a%03x-%012x", a.rng.Uint32(), a.rng.Uint32()&0xffff, a.rng.Uint32()&0xfff, a.rng.Uint32()&0xfff, a.rng.Uint64()&0xffffffffffff),
		}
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
	nodes := len(s.NodeNames)
	report("DaemonSet", "kube-system", "cilium", map[string]any{"k8s-app": "cilium"}, workload("cilium-agent", "quay.io/cilium/cilium:v1.18.2", 0,
		map[string]any{"desiredNumberScheduled": nodes, "numberReady": nodes, "numberAvailable": nodes}))
	report("StorageClass", "", "longhorn", nil, map[string]any{
		"provisioner": "driver.longhorn.io", "reclaimPolicy": "Delete", "volumeBindingMode": "Immediate", "allowVolumeExpansion": true,
		"parameters": map[string]any{"numberOfReplicas": strconv.Itoa(min(3, nodes))},
	})
	report("HelmChart", "kube-system", "longhorn", nil, map[string]any{"spec": map[string]any{
		"chart": "longhorn", "version": "1.12.0", "repo": "https://charts.longhorn.io", "targetNamespace": "longhorn-system",
	}})
	for _, app := range []string{"pos", "inventory", "telemetry"} {
		image := "registry.example.com/retail/" + app
		labels := map[string]any{"app": app}
		report("Deployment", "retail", app, labels, workload(app, image+"@sha256:"+fmt.Sprintf("%064x", a.rng.Uint64()), 2,
			map[string]any{"replicas": 2, "readyReplicas": 2, "availableReplicas": 2}))
		for i := range 2 {
			report("Pod", "retail", fmt.Sprintf("%s-%d", app, i), labels, map[string]any{
				"spec": map[string]any{"nodeName": s.NodeNames[i%nodes], "containers": []any{map[string]any{"name": app, "image": image}}},
				"status": map[string]any{
					"phase": "Running", "qosClass": "Burstable", "conditions": ready,
					"containerStatuses": []any{map[string]any{
						"name": app, "image": image, "ready": true, "started": true, "restartCount": 0, "state": map[string]any{"running": map[string]any{}},
					}},
				},
			})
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
