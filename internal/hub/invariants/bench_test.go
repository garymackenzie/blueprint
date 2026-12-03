package invariants

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
)

// benchPod is a Pod body as the cluster agent trims it (ADR-0011): spec
// fields the rules don't read, a container with ports, env and limits,
// an init container, and status.
func benchPod(i int) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"metadata":{"name":"app-%[1]d","namespace":"shop","ownerReferences":[{"kind":"ReplicaSet","name":"rs"}]},`+
		`"spec":{"nodeName":"node-%[2]d","serviceAccountName":"app","securityContext":{"runAsNonRoot":true},`+
		`"tolerations":[{"key":"node.kubernetes.io/not-ready","operator":"Exists","effect":"NoExecute","tolerationSeconds":300}],`+
		`"containers":[{"name":"app","image":"registry.example/app-%[1]d:1.%[2]d","imagePullPolicy":"IfNotPresent",`+
		`"ports":[{"containerPort":8080,"protocol":"TCP"}],"env":[{"name":"LOG_LEVEL","value":"info"}],`+
		`"resources":{"limits":{"cpu":"500m","memory":"256Mi"},"requests":{"cpu":"100m"}},"securityContext":{"privileged":false,"readOnlyRootFilesystem":true}}],`+
		`"initContainers":[{"name":"migrate","image":"registry.example/migrate:2.0","securityContext":{"allowPrivilegeEscalation":false}}]},`+
		`"status":{"phase":"Running","qosClass":"Burstable","podIP":"10.42.0.%[2]d","conditions":[{"type":"Ready","status":"True"}],`+
		`"containerStatuses":[{"name":"app","image":"registry.example/app-%[1]d:1.%[2]d","ready":true,"restartCount":0,"state":"running"}]}}`, i, i%7))
}

// BenchmarkPodRules evaluates the four Pod-reading built-in rules over
// the 1,450 Pods of ADR-0026's typical target (BenchmarkCompare in
// internal/hub/drift runs them inside the whole comparison).
func BenchmarkPodRules(b *testing.B) {
	const pods = 1450
	objects := make([]Object, pods)
	for i := range objects {
		objects[i] = Object{Agent: clusterAgent, APIVersion: "v1", Kind: "Pod", Namespace: "shop", Name: fmt.Sprintf("app-%04d", i), Body: benchPod(i)}
	}
	view := NewView(clusterSynced, objects)
	lib := Builtin()
	for _, id := range []string{"no-privileged-pods", "no-host-namespaces", "images-from-allowed-registries", "containers-have-limits"} {
		cfg := map[string]Config{id: {Params: allParams[id]}}
		b.Run(id, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				r, err := EvaluateConfig(context.Background(), lib, Target{Fleet: "f", Site: "s", Cluster: "c"}, cfg, view)
				if err != nil {
					b.Fatal(err)
				}
				if r.Results[0].Checked != pods {
					b.Fatalf("checked %d of %d pods", r.Results[0].Checked, pods)
				}
			}
		})
	}
}
