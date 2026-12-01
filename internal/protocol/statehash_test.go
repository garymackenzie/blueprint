package protocol

import (
	"testing"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
)

func res(kind, name, rv string) *agentv1.Resource {
	return &agentv1.Resource{
		Key:             &agentv1.ResourceKey{Layer: agentv1.Layer_LAYER_WORKLOADS, ApiVersion: "v1", Kind: kind, Namespace: "default", Name: name},
		ResourceVersion: rv,
	}
}

func TestStateHash(t *testing.T) {
	t.Parallel()
	a, b, c := res("Pod", "a", "1"), res("Pod", "b", "7"), res("ConfigMap", "a", "3")

	if got := ResourceKeyString(a.GetKey()); got != "6\x00v1\x00Pod\x00default\x00a" {
		t.Fatalf("key string %q", got)
	}
	// "/" in names can't make two keys collide.
	k1 := &agentv1.ResourceKey{Kind: "File", Namespace: "a", Name: "b"}
	k2 := &agentv1.ResourceKey{Kind: "File", Namespace: "", Name: "a/b"}
	if ResourceKeyString(k1) == ResourceKeyString(k2) {
		t.Fatal("keys collide")
	}
	for _, tc := range []struct {
		k  *agentv1.ResourceKey
		rv string
		ok bool
	}{
		{a.GetKey(), "1", true},
		{&agentv1.ResourceKey{Layer: 99, Kind: "Pod", Name: "a"}, "1", true}, // unknown layer from a newer agent
		{&agentv1.ResourceKey{Layer: 0, Kind: "Pod", Name: "a"}, "1", false},
		{&agentv1.ResourceKey{Layer: MaxLayer + 1, Kind: "Pod", Name: "a"}, "1", false},
		{&agentv1.ResourceKey{Layer: -1, Kind: "Pod", Name: "a"}, "1", false},
		{&agentv1.ResourceKey{Layer: 1, Kind: "Pod", Name: "a\x00b"}, "1", false},
		{&agentv1.ResourceKey{Layer: 1, Kind: "Pod", Name: "a"}, "1\x00", false},
		{&agentv1.ResourceKey{Layer: 1, Kind: "Pod", Name: string([]byte{0xff})}, "1", false},
		{&agentv1.ResourceKey{Layer: 1, Kind: "", Name: "a"}, "1", false},
		{&agentv1.ResourceKey{Layer: 1, Kind: "Pod", Name: ""}, "1", false},
	} {
		if got := ValidResourceKey(tc.k, tc.rv); got != tc.ok {
			t.Errorf("ValidResourceKey(%v, %q) = %v", tc.k, tc.rv, got)
		}
	}
	// Order doesn't matter.
	if HashOf([]*agentv1.Resource{a, b, c}) != HashOf([]*agentv1.Resource{c, a, b}) {
		t.Fatal("hash depends on order")
	}
	// Incremental updates match a full recomputation.
	h := HashOf([]*agentv1.Resource{a, b, c})
	h.Remove(b.GetKey(), "7")
	h.Add(b.GetKey(), "8")
	h.Remove(c.GetKey(), "3")
	if h != HashOf([]*agentv1.Resource{a, res("Pod", "b", "8")}) {
		t.Fatal("incremental update differs from recomputation")
	}
	// Any change of version or key changes the hash; empty is all zeros.
	if HashOf([]*agentv1.Resource{a}) == HashOf([]*agentv1.Resource{res("Pod", "a", "2")}) {
		t.Fatal("version change not detected")
	}
	if (HashOf(nil) != StateHash{}) {
		t.Fatal("empty state should hash to zero")
	}
	// Wire form round-trips; a wrong length is refused.
	if got, ok := ParseStateHash(h.Bytes()); !ok || got != h {
		t.Fatal("round trip")
	}
	if _, ok := ParseStateHash([]byte{1, 2}); ok {
		t.Fatal("short hash accepted")
	}
}
