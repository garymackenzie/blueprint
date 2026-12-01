package observe

import (
	"encoding/json"
	"errors"
	"testing"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/protocol"
)

func report(t *testing.T, kindName string, obj map[string]any) *agentv1.Resource {
	t.Helper()
	r, err := kind(t, kindName).Report(obj)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func node(name, kubelet string, ready bool, flannel string) map[string]any {
	status := "False"
	if ready {
		status = "True"
	}
	ann := map[string]any{}
	if flannel != "" {
		ann["flannel.alpha.coreos.com/backend-type"] = flannel
	}
	return map[string]any{
		"metadata": map[string]any{"name": name, "annotations": ann},
		"status": map[string]any{
			"nodeInfo":   map[string]any{"kubeletVersion": kubelet},
			"conditions": []any{map[string]any{"type": "Ready", "status": status}},
		},
	}
}

func daemonSet(ns, name, container, image string, desired, ready int) map[string]any {
	return map[string]any{
		"metadata": map[string]any{"name": name, "namespace": ns},
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"containers": []any{
			map[string]any{"name": "init-helper", "image": "busybox:1"},
			map[string]any{"name": container, "image": image},
		}}}},
		"status": map[string]any{"desiredNumberScheduled": desired, "numberReady": ready},
	}
}

func summary(t *testing.T, s *State, kind, name string) map[string]any {
	t.Helper()
	_, _, chunks := s.Snapshot()
	for _, c := range chunks {
		for _, r := range c {
			k := r.GetKey()
			if k.GetApiVersion() == SummaryAPIVersion && k.GetKind() == kind && k.GetName() == name {
				var m map[string]any
				if err := json.Unmarshal(r.GetJson(), &m); err != nil {
					t.Fatal(err)
				}
				if !protocol.ValidResourceKey(k, r.GetResourceVersion()) {
					t.Errorf("invalid key %v", k)
				}
				return m
			}
		}
	}
	return nil
}

func TestSummarizerK3sEmbeddedFlannel(t *testing.T) {
	t.Parallel()
	st := NewState()
	s := &Summarizer{State: st}
	s.Upsert(report(t, "Node", node("a", "v1.31.4+k3s1", true, "vxlan")))
	s.Upsert(report(t, "Node", node("b", "v1.31.4+k3s1", false, "vxlan")))
	s.Upsert(report(t, "Node", node("c", "v1.30.9+k3s1", true, "vxlan")))

	c := summary(t, st, "Cluster", "cluster")
	if c == nil || c["nodes"] != 3.0 || c["readyNodes"] != 2.0 {
		t.Fatalf("cluster summary = %v", c)
	}
	if v, _ := c["kubeletVersions"].([]any); len(v) != 2 || v[0] != "v1.30.9+k3s1" {
		t.Errorf("versions = %v", c["kubeletVersions"])
	}
	if d, _ := c["distributions"].([]any); len(d) != 1 || d[0] != "k3s" {
		t.Errorf("distributions = %v", c["distributions"])
	}
	f := summary(t, st, "CNI", "flannel")
	if f == nil || f["source"] != "embedded" || f["desired"] != 3.0 || f["ready"] != 2.0 || f["healthy"] != false {
		t.Fatalf("flannel summary = %v", f)
	}

	// A flannel DaemonSet takes over; deleting it brings the embedded view back.
	ds := report(t, "DaemonSet", daemonSet("kube-flannel", "kube-flannel-ds", "kube-flannel", "ghcr.io/flannel-io/flannel:v0.26.1", 3, 3))
	s.Upsert(ds)
	if f = summary(t, st, "CNI", "flannel"); f["source"] != "daemonset/kube-flannel/kube-flannel-ds" || f["version"] != "v0.26.1" || f["healthy"] != true {
		t.Fatalf("flannel daemonset summary = %v", f)
	}
	s.Upsert(report(t, "Node", node("a", "v1.31.4+k3s1", true, "host-gw"))) // node changes don't override the DaemonSet
	if f = summary(t, st, "CNI", "flannel"); f["source"] != "daemonset/kube-flannel/kube-flannel-ds" {
		t.Fatalf("node update overrode the DaemonSet: %v", f)
	}
	s.Delete(ds.GetKey())
	if f = summary(t, st, "CNI", "flannel"); f["source"] != "embedded" {
		t.Fatalf("after DaemonSet delete: %v", f)
	}

	for _, n := range []string{"a", "b", "c"} {
		s.Delete(kind(t, "Node").Key("", n))
	}
	if summary(t, st, "CNI", "flannel") != nil {
		t.Error("flannel summary kept with no nodes")
	}
	if c = summary(t, st, "Cluster", "cluster"); c["nodes"] != 0.0 {
		t.Errorf("cluster after deleting nodes = %v", c)
	}
}

func TestSummarizerCiliumDaemonSet(t *testing.T) {
	t.Parallel()
	st := NewState()
	s := &Summarizer{State: st}
	s.Upsert(report(t, "Node", node("a", "v1.32.1", true, "")))
	ds := report(t, "DaemonSet", daemonSet("kube-system", "cilium", "cilium-agent", "quay.io/cilium/cilium:v1.16.5@sha256:abc", 1, 0))
	s.Upsert(ds)
	c := summary(t, st, "CNI", "cilium")
	if c == nil || c["version"] != "v1.16.5" || c["image"] != "quay.io/cilium/cilium:v1.16.5@sha256:abc" || c["healthy"] != false {
		t.Fatalf("cilium summary = %v", c)
	}
	if summary(t, st, "CNI", "flannel") != nil {
		t.Error("flannel reported on a non-k3s cluster")
	}
	if d := summary(t, st, "Cluster", "cluster")["distributions"].([]any); d[0] != "kubernetes" {
		t.Errorf("distribution = %v", d)
	}
	if s.Upsert(ds) {
		t.Error("unchanged DaemonSet reported as a change")
	}
	s.Upsert(report(t, "DaemonSet", daemonSet("kube-system", "coredns-helper", "x", "x:1", 1, 1))) // not a CNI
	s.Delete(ds.GetKey())
	if summary(t, st, "CNI", "cilium") != nil {
		t.Error("cilium summary kept after its DaemonSet went")
	}
	if s.Delete(ds.GetKey()) {
		t.Error("second delete reported a change")
	}
	// Unparseable reports are ignored, not fatal.
	s.mu.Lock()
	s.node(&agentv1.Resource{Key: kind(t, "Node").Key("", "x"), Json: []byte("{")})
	s.daemonSet(&agentv1.Resource{Key: kind(t, "DaemonSet").Key("kube-system", "cilium"), Json: []byte("{")})
	s.mu.Unlock()
}

func TestHelpers(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"nginx": "", "nginx:1.27": "1.27", "reg:5000/app": "", "reg:5000/app:v2": "v2", "app@sha256:abc": "", "app:v3@sha256:abc": "v3",
	} {
		if got := imageTag(in); got != want {
			t.Errorf("imageTag(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{"v1.31.4+k3s1": "k3s", "v1.31.4+rke2r1": "rke2", "v1.31.4": "kubernetes", "": ""} {
		if got := distribution(in); got != want {
			t.Errorf("distribution(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSelectKinds(t *testing.T) {
	t.Parallel()
	all := DefaultKinds()
	got, err := SelectKinds(all, []string{"configmap", " Pod ", ""})
	if err != nil || len(got) != len(all)-2 {
		t.Fatalf("SelectKinds = %d kinds, %v", len(got), err)
	}
	for _, k := range got {
		if k.Kind == "ConfigMap" || k.Kind == "Pod" {
			t.Errorf("%s not excluded", k.Kind)
		}
	}
	if _, err := SelectKinds(all, []string{"Secret"}); !errors.Is(err, ErrUnknownKind) {
		t.Errorf("unknown kind: err = %v", err)
	}
}
