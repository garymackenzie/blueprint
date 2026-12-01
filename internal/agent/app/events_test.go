package app

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

func event(ns, name, reason string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Event",
		"metadata": map[string]any{"namespace": ns, "name": name},
		"reason":   reason,
	}}
}

func listAll(t *testing.T, c clusterEvents, ns string, maxEvents int) ([]string, bool) {
	t.Helper()
	var reasons []string
	complete, err := c.ListEvents(context.Background(), ns, "", maxEvents, func(o map[string]any) { reasons = append(reasons, o["reason"].(string)) })
	if err != nil {
		t.Fatal(err)
	}
	return reasons, complete
}

func TestClusterEvents(t *testing.T) {
	t.Parallel()
	dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{eventsGVR: "EventList"},
		event("default", "e1", "BackOff"), event("kube-system", "e2", "Pulled"), event("kube-system", "e3", "Started"))
	c := clusterEvents{dyn: dyn}
	if got, complete := listAll(t, c, "default", 10); len(got) != 1 || got[0] != "BackOff" || !complete {
		t.Fatalf("default namespace: %v complete=%v", got, complete)
	}
	if got, complete := listAll(t, c, "", 10); len(got) != 3 || !complete {
		t.Fatalf("all namespaces: %v complete=%v", got, complete)
	}
	if got, complete := listAll(t, c, "", 2); len(got) != 2 || complete {
		t.Fatalf("capped: %v complete=%v", got, complete)
	}
	// Pages are followed.
	calls := 0
	dyn.PrependReactor("list", "events", func(k8stesting.Action) (bool, runtime.Object, error) {
		calls++
		l := &unstructured.UnstructuredList{Object: map[string]any{"apiVersion": "v1", "kind": "EventList"}}
		l.Items = []unstructured.Unstructured{*event("default", fmt.Sprintf("p%d", calls), fmt.Sprintf("page%d", calls))}
		if calls < 3 {
			l.SetContinue(fmt.Sprintf("c%d", calls))
		}
		return true, l, nil
	})
	if got, complete := listAll(t, c, "", 10); len(got) != 3 || got[2] != "page3" || !complete {
		t.Fatalf("paged: %v complete=%v", got, complete)
	}
	dyn.PrependReactor("list", "events", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("forbidden")
	})
	if _, err := c.ListEvents(context.Background(), "", "", 10, func(map[string]any) {}); err == nil {
		t.Fatal("list error not returned")
	}
}
