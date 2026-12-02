package observe

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/protocol"
)

func kind(t *testing.T, name string) Kind {
	t.Helper()
	for _, k := range DefaultKinds() {
		if k.Kind == name {
			return k
		}
	}
	t.Fatalf("no kind %s", name)
	return Kind{}
}

func decode(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func body(t *testing.T, r *agentv1.Resource) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(r.GetJson(), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

const pod = `{
  "apiVersion": "v1", "kind": "Pod",
  "metadata": {
    "name": "till", "namespace": "shop", "uid": "u1", "resourceVersion": "100",
    "labels": {"app": "till"},
    "annotations": {"kubectl.kubernetes.io/last-applied-configuration": "{\"spec\":{\"env\":\"hunter2\"}}", "team": "pos"},
    "managedFields": [{"manager": "kubectl"}],
    "ownerReferences": [{"kind": "ReplicaSet", "name": "till-abc", "uid": "x", "controller": true}]
  },
  "spec": {
    "nodeName": "n1", "serviceAccountName": "till", "hostNetwork": false,
    "containers": [{
      "name": "app", "image": "registry/till:1.2", "resources": {"limits": {"memory": "64Mi"}},
      "securityContext": {"privileged": false},
      "env": [{"name": "DB_PASSWORD", "value": "hunter2"}, {"name": "DB_HOST", "valueFrom": {"configMapKeyRef": {"name": "db", "key": "host"}}}],
      "args": ["--port=8080", "--api-token=abc123", "--password", "s3cret"],
      "volumeMounts": [{"name": "data", "mountPath": "/data"}]
    }]
  },
  "status": {
    "phase": "Running", "qosClass": "Burstable", "podIP": "10.0.0.5",
    "conditions": [{"type": "Ready", "status": "True", "lastProbeTime": null, "lastTransitionTime": "2026-12-01T00:00:00Z"}],
    "containerStatuses": [{"name": "app", "image": "registry/till:1.2", "imageID": "registry/till@sha256:abc", "ready": true, "restartCount": 2,
      "state": {"running": {"startedAt": "2026-12-01T00:00:00Z"}}}]
  }
}`

func TestPodReportIsTrimmedAndRedacted(t *testing.T) {
	t.Parallel()
	k := kind(t, "Pod")
	r, err := k.Report(decode(t, pod))
	if err != nil {
		t.Fatal(err)
	}
	wantKey := &agentv1.ResourceKey{Layer: agentv1.Layer_LAYER_WORKLOADS, ApiVersion: "v1", Kind: "Pod", Namespace: "shop", Name: "till"}
	if protocol.ResourceKeyString(r.GetKey()) != protocol.ResourceKeyString(wantKey) {
		t.Fatalf("key %v", r.GetKey())
	}
	raw := string(r.GetJson())
	for _, leak := range []string{"hunter2", "abc123", "s3cret", "managedFields", "last-applied", "volumeMounts", "lastTransitionTime"} {
		if strings.Contains(raw, leak) {
			t.Errorf("report contains %q: %s", leak, raw)
		}
	}
	got := body(t, r)
	c := got["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)
	want := []any{
		map[string]any{"name": "DB_PASSWORD", "value": Redacted},
		map[string]any{"name": "DB_HOST", "valueFrom": map[string]any{"configMapKeyRef": map[string]any{"name": "db", "key": "host"}}},
	}
	if d := cmp.Diff(want, c["env"]); d != "" {
		t.Errorf("env (-want +got):\n%s", d)
	}
	if d := cmp.Diff([]any{"--port=8080", "--api-token=" + Redacted, "--password", Redacted}, c["args"]); d != "" {
		t.Errorf("args (-want +got):\n%s", d)
	}
	cs := got["status"].(map[string]any)["containerStatuses"].([]any)[0].(map[string]any)
	if cs["imageID"] != "registry/till@sha256:abc" || cs["restartCount"] != float64(2) || cs["state"] != "running" || cs["ready"] != true {
		t.Errorf("container status: %v", cs)
	}
	meta := got["metadata"].(map[string]any)
	if d := cmp.Diff(map[string]any{"team": "pos"}, meta["annotations"]); d != "" {
		t.Errorf("annotations: %s", d)
	}
	if d := cmp.Diff([]any{map[string]any{"kind": "ReplicaSet", "name": "till-abc"}}, meta["ownerReferences"]); d != "" {
		t.Errorf("owners: %s", d)
	}

	// The version is a content hash: a change Blueprint doesn't report (a
	// new resourceVersion, a probe timestamp) leaves it alone; a reported
	// change moves it.
	again := decode(t, pod)
	again["metadata"].(map[string]any)["resourceVersion"] = "101"
	if r2, _ := k.Report(again); r2.GetResourceVersion() != r.GetResourceVersion() {
		t.Error("unreported change altered the version")
	}
	again["status"].(map[string]any)["containerStatuses"].([]any)[0].(map[string]any)["restartCount"] = float64(3)
	if r3, _ := k.Report(again); r3.GetResourceVersion() == r.GetResourceVersion() {
		t.Error("restart count change not reflected in the version")
	}
}

func TestOtherKinds(t *testing.T) {
	t.Parallel()
	// ConfigMaps: data only for the CNI allowlist.
	cm := kind(t, "ConfigMap")
	secretish, _ := cm.Report(decode(t, `{"metadata":{"name":"app-config","namespace":"shop"},"data":{"password":"x"}}`))
	if strings.Contains(string(secretish.GetJson()), "password") {
		t.Errorf("non-allowlisted ConfigMap data reported: %s", secretish.GetJson())
	}
	cilium, _ := cm.Report(decode(t, `{"metadata":{"name":"cilium-config","namespace":"kube-system"},"data":{"tunnel":"vxlan"}}`))
	if !strings.Contains(string(cilium.GetJson()), "vxlan") {
		t.Errorf("CNI config not reported: %s", cilium.GetJson())
	}
	// Namespaces are metadata only.
	ns := kind(t, "Namespace")
	if !ns.MetadataOnly() || kind(t, "Pod").MetadataOnly() {
		t.Fatal("metadata-only flags")
	}
	r, _ := ns.Report(decode(t, `{"metadata":{"name":"shop","labels":{"tier":"edge"}},"spec":{"finalizers":["kubernetes"]}}`))
	if d := cmp.Diff(map[string]any{"metadata": map[string]any{"name": "shop", "labels": map[string]any{"tier": "edge"}}}, body(t, r)); d != "" {
		t.Errorf("namespace: %s", d)
	}
	// Workloads keep the template's containers, redacted.
	dep := kind(t, "Deployment")
	r, err := dep.Report(decode(t, `{"metadata":{"name":"till","namespace":"shop"},"spec":{"replicas":2,"template":{"metadata":{"labels":{"app":"till"}},"spec":{"containers":[{"name":"app","image":"till:1","env":[{"name":"K","value":"secret"}]}]}}},"status":{"readyReplicas":2,"conditions":[{"type":"Available","status":"True","message":"ok"}]}}`))
	if err != nil || strings.Contains(string(r.GetJson()), `"secret"`) || !strings.Contains(string(r.GetJson()), `"readyReplicas":2`) {
		t.Errorf("deployment: %s %v", r.GetJson(), err)
	}
	// Nodes, CRDs, HelmCharts (values never reported), StorageClasses.
	node, _ := kind(t, "Node").Report(decode(t, `{"metadata":{"name":"n1"},"status":{"nodeInfo":{"kubeletVersion":"v1.31.4+k3s1"},"conditions":[{"type":"Ready","status":"True","lastHeartbeatTime":"x"}]}}`))
	if !strings.Contains(string(node.GetJson()), "v1.31.4+k3s1") || strings.Contains(string(node.GetJson()), "lastHeartbeatTime") {
		t.Errorf("node: %s", node.GetJson())
	}
	crd, _ := kind(t, "CustomResourceDefinition").Report(decode(t, `{"metadata":{"name":"volumes.longhorn.io"},"spec":{"group":"longhorn.io","scope":"Namespaced","names":{"kind":"Volume"},"versions":[{"name":"v1beta2","served":true,"storage":true,"schema":{"big":"x"}}]}}`))
	if !strings.Contains(string(crd.GetJson()), `"kind":"Volume"`) || strings.Contains(string(crd.GetJson()), "schema") {
		t.Errorf("crd: %s", crd.GetJson())
	}
	hc, _ := kind(t, "HelmChart").Report(decode(t, `{"metadata":{"name":"traefik","namespace":"kube-system"},"spec":{"chart":"traefik","version":"27.0.0","valuesContent":"password: x"}}`))
	if strings.Contains(string(hc.GetJson()), "password") || !strings.Contains(string(hc.GetJson()), "27.0.0") {
		t.Errorf("helmchart: %s", hc.GetJson())
	}
	sc, _ := kind(t, "StorageClass").Report(decode(t, `{"metadata":{"name":"longhorn"},"provisioner":"driver.longhorn.io","reclaimPolicy":"Delete"}`))
	if !strings.Contains(string(sc.GetJson()), "driver.longhorn.io") {
		t.Errorf("storageclass: %s", sc.GetJson())
	}
	// An object without a name can't be reported.
	if _, err = dep.Report(decode(t, `{"metadata":{}}`)); err == nil {
		t.Error("nameless object reported")
	}
	if kind(t, "Pod").APIVersion() != "v1" || dep.APIVersion() != "apps/v1" {
		t.Error("api versions")
	}
}

func res(name, rv string) *agentv1.Resource {
	return &agentv1.Resource{Key: &agentv1.ResourceKey{Layer: agentv1.Layer_LAYER_WORKLOADS, ApiVersion: "v1", Kind: "Pod", Namespace: "ns", Name: name}, ResourceVersion: rv, Json: []byte(`{}`)}
}

func TestStateDeltasAndHash(t *testing.T) {
	t.Parallel()
	s := NewState()
	if gen, hash := s.Version(); gen != 0 || len(hash) != 32 {
		t.Fatalf("empty: %d %x", gen, hash)
	}
	if s.Flush() != nil {
		t.Fatal("delta with nothing pending")
	}
	a, b := res("a", "1"), res("b", "1")
	s.Upsert(a)
	s.Upsert(b)
	if s.Upsert(res("a", "1")) {
		t.Error("same version counted as a change")
	}
	// Pending changes aren't in the reported hash until flushed.
	if gen, hash := s.Version(); gen != 0 || string(hash) != string(protocol.HashOf(nil).Bytes()) {
		t.Fatal("pending changes leaked into the reported version")
	}
	d := s.Flush()
	if d.GetBaseGeneration() != 0 || d.GetGeneration() != 1 || len(d.GetChanges()) != 2 {
		t.Fatalf("first delta: %v", d)
	}
	if gen, hash := s.Version(); gen != 1 || string(hash) != string(protocol.HashOf([]*agentv1.Resource{a, b}).Bytes()) {
		t.Fatal("version after flush")
	}
	// Changes to one key coalesce: upsert then delete is one delete; a
	// delete then re-add is one upsert.
	s.Upsert(res("a", "2"))
	s.Delete(a.GetKey())
	s.Delete(b.GetKey())
	s.Upsert(res("b", "3"))
	if s.Delete(res("zz", "1").GetKey()) {
		t.Error("deleting an unknown resource counted as a change")
	}
	d = s.Flush()
	if len(d.GetChanges()) != 2 || d.GetChanges()[0].GetOp() != agentv1.Change_OP_DELETE || d.GetChanges()[1].GetOp() != agentv1.Change_OP_UPSERT {
		t.Fatalf("coalesced delta: %v", d)
	}
	if d.GetChanges()[0].GetResource().GetResourceVersion() != "2" {
		t.Errorf("delete carries the last version: %v", d.GetChanges()[0])
	}
	if gen, hash := s.Version(); gen != 2 || string(hash) != string(protocol.HashOf([]*agentv1.Resource{res("b", "3")}).Bytes()) || s.Len() != 1 {
		t.Fatal("version after the second delta")
	}
}

func TestStateSnapshot(t *testing.T) {
	t.Parallel()
	s := NewState()
	big := strings.Repeat("x", 100<<10) // ~100 KiB each: several chunks
	var all []*agentv1.Resource
	for i := range 12 {
		r := res(string(rune('a'+i)), "1")
		r.Json = []byte(`{"pad":"` + big + `"}`)
		all = append(all, r)
		s.Upsert(r)
	}
	// A snapshot folds pending changes in at a new generation.
	gen, hash, chunks := s.Snapshot()
	if gen != 1 || string(hash) != string(protocol.HashOf(all).Bytes()) {
		t.Fatalf("snapshot generation %d / hash", gen)
	}
	n := 0
	for _, c := range chunks {
		size := 0
		for _, r := range c {
			size += len(r.GetJson())
		}
		if size > MaxChunkBytes {
			t.Errorf("chunk of %d bytes", size)
		}
		n += len(c)
	}
	if n != 12 || len(chunks) < 3 {
		t.Fatalf("%d resources in %d chunks", n, len(chunks))
	}
	if s.Flush() != nil {
		t.Fatal("changes folded into the snapshot sent again as a delta")
	}
	if gen2, _, _ := s.Snapshot(); gen2 != 1 {
		t.Error("a snapshot with nothing new moved the generation")
	}
	if _, _, empty := NewState().Snapshot(); len(empty) != 0 {
		t.Error("empty state has chunks")
	}
}

func TestRedactHelpers(t *testing.T) {
	t.Parallel()
	if redactEnv("nope") != nil || redactArgs(42) != nil {
		t.Error("non-lists")
	}
	if got := redactEnv([]any{"bad", map[string]any{"name": "A"}}); len(got.([]any)) != 1 {
		t.Errorf("env: %v", got)
	}
	for _, tc := range []struct{ in, want []any }{
		{[]any{"--secret-file=/x", 7, "run"}, []any{"--secret-file=/x", 7, "run"}}, // a path to the secret, not the secret
		{[]any{"--token", "-abc"}, []any{"--token", Redacted}},                     // a credential can start with "-"
		{[]any{"--dsn", "u:p@tcp(db)/x"}, []any{"--dsn", Redacted}},
		// Flags that merely mention auth or token keep themselves and the next flag.
		{
			[]any{"--anonymous-auth", "--bind-address=0.0.0.0", "--authorization-mode=Node,RBAC", "--enable-bootstrap-token-auth", "--secure-port=6443"},
			[]any{"--anonymous-auth", "--bind-address=0.0.0.0", "--authorization-mode=Node,RBAC", "--enable-bootstrap-token-auth", "--secure-port=6443"},
		},
		{[]any{"--db-password-file=/etc/x", "--private-key", "k"}, []any{"--db-password-file=/etc/x", "--private-key", Redacted}},
		{[]any{"mysecretvalue"}, []any{Redacted}},
		{[]any{"--token", "abc", "serve"}, []any{"--token", Redacted, "serve"}},
	} {
		if d := cmp.Diff(tc.want, redactArgs(tc.in)); d != "" {
			t.Errorf("%v (-want +got):\n%s", tc.in, d)
		}
	}
}

func TestFlushBoundsDeltaSize(t *testing.T) {
	t.Parallel()
	s := NewState()
	pad := strings.Repeat("y", 100<<10)
	var all []*agentv1.Resource
	for i := range 15 { // ~1.5 MiB of changes
		r := res(string(rune('a'+i)), "1")
		r.Json = []byte(`{"p":"` + pad + `"}`)
		all = append(all, r)
		s.Upsert(r)
	}
	deltas := 0
	for d := s.Flush(); d != nil; d = s.Flush() {
		deltas++
		if d.GetGeneration() != d.GetBaseGeneration()+1 || proto.Size(d) > MaxChunkBytes+(64<<10) {
			t.Fatalf("delta %d: gen %d->%d, %d bytes", deltas, d.GetBaseGeneration(), d.GetGeneration(), proto.Size(d))
		}
		// After each partial flush, the reported hash is that of exactly
		// what has been flushed so far.
		gen, hash := s.Version()
		if gen != uint64(deltas) || len(hash) != 32 {
			t.Fatalf("version after delta %d: %d", deltas, gen)
		}
	}
	if deltas < 3 {
		t.Fatalf("1.5 MiB of changes in %d deltas", deltas)
	}
	if _, hash := s.Version(); string(hash) != string(protocol.HashOf(all).Bytes()) {
		t.Fatal("hash after all deltas differs from the full state")
	}
	// A partial flush followed by a delete keeps the hash right.
	s.Delete(all[0].GetKey())
	s.Flush()
	if _, hash := s.Version(); string(hash) != string(protocol.HashOf(all[1:]).Bytes()) {
		t.Fatal("hash after a delete")
	}
}

func TestSanitizeAndAnnotations(t *testing.T) {
	t.Parallel()
	// NUL anywhere is replaced (Postgres refuses it; one object would block
	// the agent's whole state); URL credentials are redacted everywhere.
	pod := kind(t, "Pod")
	r, err := pod.Report(map[string]any{
		"metadata": map[string]any{"name": "p", "namespace": "n", "annotations": map[string]any{
			"note":                    "bad\x00value",
			"kapp.k14s.io/original":   strings.Repeat("z", 1000),
			"example.com/db-password": "hunter2",
			"k3s.io/node-args":        `["server","--token","K10abc","--datastore-endpoint=mysql://u:pw@tcp(db)/k3s"]`,
			"k3s.io/node-env":         `{"K3S_TOKEN":"K10abc"}`,
			"example.com/repo":        "https://user:pw@charts.example.com",
		}},
		"spec": map[string]any{"containers": []any{map[string]any{"name": "c", "image": "i", "args": []any{"--endpoint=redis://:pw@host:6379"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	raw := string(r.GetJson())
	for _, leak := range []string{"\\u0000", "hunter2", "K10abc", "u:pw", ":pw@", "user:pw", "zzzzzzzzzz"} {
		if strings.Contains(raw, leak) {
			t.Errorf("report contains %q: %s", leak, raw)
		}
	}
	for _, kept := range []string{"bad\uFFFDvalue", "[omitted: 1000 bytes]", "--datastore-endpoint=", "charts.example.com"} {
		if !strings.Contains(raw, kept) {
			t.Errorf("report lacks %q: %s", kept, raw)
		}
	}
	// Restricted objects (metadata-only kinds, ConfigMaps outside the
	// allowlist) report no annotations at all.
	cm, _ := kind(t, "ConfigMap").Report(map[string]any{"metadata": map[string]any{
		"name": "x", "namespace": "n",
		"annotations": map[string]any{"copy": `{"data":{"pw":"s"}}`},
	}, "data": map[string]any{"pw": "s"}})
	if strings.Contains(string(cm.GetJson()), "copy") {
		t.Errorf("restricted object kept annotations: %s", cm.GetJson())
	}
	// StorageClass literal credentials are redacted; secret references kept.
	sc, _ := kind(t, "StorageClass").Report(map[string]any{
		"metadata": map[string]any{"name": "s"}, "provisioner": "p",
		"parameters": map[string]any{"restuserkey": "x", "password": "p1", "csi.storage.k8s.io/node-stage-secret-name": "ref", "fsType": "ext4"},
	})
	if strings.Contains(string(sc.GetJson()), "p1") || !strings.Contains(string(sc.GetJson()), "ref") || !strings.Contains(string(sc.GetJson()), "ext4") {
		t.Errorf("storageclass params: %s", sc.GetJson())
	}
	// Malformed node annotations are redacted entirely.
	if redactAnnotation("rke2.io/node-args", "not json") != Redacted || redactAnnotation("rke2.io/node-env", "x") != Redacted {
		t.Error("malformed node annotations")
	}
	for in, want := range map[string]string{
		"--database-url=postgres://admin:S3cr3t@db:5432/app": "--database-url=postgres://[redacted]@db:5432/app",
		"postgres://u:p@ss@host/db":                          "postgres://[redacted]@host/db",
		"postgres://u:pa/ss@host":                            "postgres://[redacted]@host",
		"docker-pullable://nginx@sha256:abc":                 "docker-pullable://nginx@sha256:abc",
	} {
		if got := cleanString(in); got != want {
			t.Errorf("cleanString(%q) = %q, want %q", in, got, want)
		}
	}
	// Keys that clean to the same key: always the same winner.
	m := map[string]any{"a\x00": 1, "a\uFFFD": 2}
	for range 20 {
		if sanitize(m).(map[string]any)["a\uFFFD"] != 1 {
			t.Fatal("colliding keys: unstable winner")
		}
	}
	sc2 := redactSecretishKeys(map[string]any{"adminSecretName": "ref", "userSecretNamespace": "ns", "restuserkey": "pw"}).(map[string]any)
	if sc2["adminSecretName"] != "ref" || sc2["userSecretNamespace"] != "ns" || sc2["restuserkey"] != Redacted {
		t.Errorf("storage parameter keys: %v", sc2)
	}
	if sanitize(42) != 42 || redactSecretishKeys("x") != "x" {
		t.Error("non-maps")
	}
}

func TestRedactConfig(t *testing.T) {
	t.Parallel()
	in := map[string]any{
		"token":              "K10abc::server:secret",
		"agent-token":        "x",
		"datastore-endpoint": "postgres://k3s:hunter2@db:5432/k3s",
		"node-label":         []any{"zone=a", "role=edge"},
		"etcd-s3":            true,
		"nested":             map[string]any{"etcd-s3-secret-key": "s", "region": "eu"},
		"tls-san":            []any{map[string]any{"password": "p"}},
		"cluster-cidr":       "10.42.0.0/16",
		"max-pods":           110,
	}
	got, _ := json.Marshal(RedactConfig(in))
	want := `{"agent-token":"[redacted]","cluster-cidr":"10.42.0.0/16","datastore-endpoint":"postgres://[redacted]@db:5432/k3s","etcd-s3":true,"max-pods":110,"nested":{"etcd-s3-secret-key":"[redacted]","region":"eu"},"node-label":["zone=a","role=edge"],"tls-san":[{"password":"[redacted]"}],"token":"[redacted]"}`
	if string(got) != want {
		t.Errorf("RedactConfig =\n%s\nwant\n%s", got, want)
	}
}

func TestRedactKernelArgs(t *testing.T) {
	t.Parallel()
	in := "BOOT_IMAGE=/boot/vmlinuz root=UUID=1234 rw quiet ignition.config.url=https://u:p@cfg/x rd.luks.key=/k.bin combustion.token=abc mitigations=auto bearerXYZ -- --api-key s3cr3t --password hunter2 --addr 0.0.0.0:2024 --tcp-readiness-only"
	want := "BOOT_IMAGE=/boot/vmlinuz root=UUID=1234 rw quiet ignition.config.url=https://[redacted]@cfg/x rd.luks.key=[redacted] combustion.token=[redacted] mitigations=auto [redacted] -- --api-key [redacted] --password [redacted] --addr 0.0.0.0:2024 --tcp-readiness-only"
	if got := RedactKernelArgs(in); got != want {
		t.Errorf("RedactKernelArgs =\n%s\nwant\n%s", got, want)
	}
}

func TestStateSync(t *testing.T) {
	t.Parallel()
	res := func(name, rv string) *agentv1.Resource {
		return &agentv1.Resource{Key: &agentv1.ResourceKey{Layer: agentv1.Layer_LAYER_OS, ApiVersion: "node.blueprint.dev/v1alpha1", Kind: "Package", Name: name}, ResourceVersion: rv, Json: []byte("{}")}
	}
	s := NewState()
	if n := s.Sync([]*agentv1.Resource{res("a", "1"), res("b", "1")}, nil); n != 2 || s.Len() != 2 {
		t.Fatalf("first sync: %d changed, %d held", n, s.Len())
	}
	if n := s.Sync([]*agentv1.Resource{res("a", "1"), res("b", "1")}, nil); n != 0 {
		t.Errorf("unchanged sync changed %d", n)
	}
	if n := s.Sync([]*agentv1.Resource{res("a", "2"), res("c", "1")}, nil); n != 3 || s.Len() != 2 {
		t.Errorf("third sync: %d changed (want 3: a updated, c added, b deleted), %d held", n, s.Len())
	}
	d := s.Flush()
	if d == nil || len(d.GetChanges()) != 3 {
		t.Fatalf("delta = %v", d)
	}
	// Retained resources survive a sync that doesn't include them.
	keepC := func(k *agentv1.ResourceKey) bool { return k.GetName() == "c" }
	if n := s.Sync([]*agentv1.Resource{res("a", "2")}, keepC); n != 0 || s.Len() != 2 {
		t.Errorf("retaining sync: %d changed, %d held", n, s.Len())
	}
}

func TestStateSyncScope(t *testing.T) {
	t.Parallel()
	res := func(layer agentv1.Layer, name string) *agentv1.Resource {
		return &agentv1.Resource{Key: &agentv1.ResourceKey{Layer: layer, ApiVersion: "node.blueprint.dev/v1alpha1", Kind: "K", Name: name}, ResourceVersion: "1", Json: []byte("{}")}
	}
	fw := func(k *agentv1.ResourceKey) bool { return k.GetLayer() == agentv1.Layer_LAYER_FIRMWARE }
	osOwn := func(k *agentv1.ResourceKey) bool { return !fw(k) }
	s := NewState()
	s.SyncScope(osOwn, []*agentv1.Resource{res(agentv1.Layer_LAYER_OS, "pkg")}, nil)
	s.SyncScope(fw, []*agentv1.Resource{res(agentv1.Layer_LAYER_FIRMWARE, "bios"), res(agentv1.Layer_LAYER_FIRMWARE, "nic")}, nil)
	if s.Len() != 3 {
		t.Fatalf("held %d, want both sources' resources", s.Len())
	}
	// An OS collection doesn't delete firmware, and vice versa.
	if n := s.SyncScope(osOwn, []*agentv1.Resource{res(agentv1.Layer_LAYER_OS, "pkg")}, nil); n != 0 || s.Len() != 3 {
		t.Errorf("OS sync: %d changed, %d held", n, s.Len())
	}
	keepNIC := func(k *agentv1.ResourceKey) bool { return k.GetName() == "nic" }
	if n := s.SyncScope(fw, []*agentv1.Resource{res(agentv1.Layer_LAYER_FIRMWARE, "status")}, keepNIC); n != 2 || s.Len() != 3 {
		t.Errorf("firmware sync: %d changed (status added, bios deleted, nic retained), %d held", n, s.Len())
	}
}

func TestRedactConfigWithFingerprint(t *testing.T) {
	t.Parallel()
	fp := func(s string) string { return "[fp:" + s + "]" } // a real one is a salted HMAC
	in := map[string]any{"token": "abc", "nested": map[string]any{"password": 42, "keys": map[string]any{"b": 1, "a": 2}}, "region": "eu"}
	got, _ := json.Marshal(RedactConfigWith(in, fp))
	want := `{"nested":{"keys":{"a":2,"b":1},"password":"[fp:42]"},"region":"eu","token":"[fp:abc]"}`
	if string(got) != want {
		t.Errorf("got %s\nwant %s", got, want)
	}
	obj, _ := json.Marshal(RedactConfigWith(map[string]any{"secret": map[string]any{"b": 1, "a": 2}}, fp))
	if string(obj) != `{"secret":"[fp:{\"a\":2,\"b\":1}]"}` {
		t.Errorf("object secret = %s", obj)
	}
	if v := redactedValue(make(chan int), fp); v != Redacted {
		t.Errorf("unencodable secret = %q", v)
	}
}

func TestStateResourcesSortedAndFiltered(t *testing.T) {
	t.Parallel()
	st := NewState()
	for _, k := range []*agentv1.ResourceKey{
		{Layer: agentv1.Layer_LAYER_WORKLOADS, ApiVersion: "v1", Kind: "Pod", Namespace: "b", Name: "x"},
		{Layer: agentv1.Layer_LAYER_WORKLOADS, ApiVersion: "v1", Kind: "Pod", Namespace: "a", Name: "y"},
		{Layer: agentv1.Layer_LAYER_KUBERNETES, ApiVersion: "v1", Kind: "Node", Name: "n1"},
		{Layer: agentv1.Layer_LAYER_WORKLOADS, ApiVersion: "v2", Kind: "Pod", Namespace: "a", Name: "y"},
	} {
		st.Upsert(&agentv1.Resource{Key: k, ResourceVersion: "1", Json: []byte(`{}`)})
	}
	var got []string
	for _, r := range st.Resources(nil) {
		k := r.GetKey()
		got = append(got, k.GetKind()+"/"+k.GetNamespace()+"/"+k.GetName()+"@"+k.GetApiVersion())
	}
	want := []string{"Node//n1@v1", "Pod/a/y@v1", "Pod/a/y@v2", "Pod/b/x@v1"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("order = %v, want %v", got, want)
	}
	pods := st.Resources(func(k *agentv1.ResourceKey) bool { return k.GetKind() == "Pod" })
	if len(pods) != 3 {
		t.Fatalf("filtered = %d, want 3", len(pods))
	}
	same := &agentv1.ResourceKey{Layer: agentv1.Layer_LAYER_OS, Kind: "K", Name: "n"}
	other := &agentv1.ResourceKey{Layer: agentv1.Layer_LAYER_FIRMWARE, Kind: "K", Name: "n"}
	if !KeyLess(other, same) || KeyLess(same, other) || KeyLess(same, same) {
		t.Fatal("layer breaks ties")
	}
}
