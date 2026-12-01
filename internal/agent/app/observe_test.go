package app

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"k8s.io/client-go/rest"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/observe"
)

type fakeTunnel struct {
	mu        sync.Mutex
	connected bool
	fail      bool
	frames    []*agentv1.Frame
}

func (f *fakeTunnel) Connected() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connected
}

func (f *fakeTunnel) Send(_ context.Context, fr *agentv1.Frame) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		return errors.New("tunnel closed")
	}
	f.frames = append(f.frames, fr)
	return nil
}

func (f *fakeTunnel) set(connected, fail bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.connected, f.fail = connected, fail
}

func (f *fakeTunnel) generations() []uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []uint64
	for _, fr := range f.frames {
		out = append(out, fr.GetDelta().GetGeneration())
	}
	return out
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func resource(name string) *agentv1.Resource {
	return &agentv1.Resource{
		Key:             &agentv1.ResourceKey{Layer: agentv1.Layer_LAYER_WORKLOADS, ApiVersion: "v1", Kind: "Pod", Namespace: "ns", Name: name},
		ResourceVersion: "v-" + name, Json: []byte(`{}`),
	}
}

func TestFlushLoop(t *testing.T) {
	t.Parallel()
	st := observe.NewState()
	tun := &fakeTunnel{}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- flushLoop(ctx, st, tun, time.Millisecond, slog.New(slog.DiscardHandler)) }()

	st.Upsert(resource("a"))
	time.Sleep(20 * time.Millisecond)
	if g, _ := st.Version(); g != 0 || len(tun.generations()) != 0 {
		t.Fatalf("flushed while disconnected: generation %d, frames %v", g, tun.generations())
	}

	tun.set(true, false)
	waitFor(t, "first delta", func() bool { return len(tun.generations()) == 1 })

	tun.set(true, true) // a failed send drops the delta; the hub resyncs on the gap
	st.Upsert(resource("b"))
	waitFor(t, "failed flush", func() bool { g, _ := st.Version(); return g == 2 })

	tun.set(true, false)
	st.Upsert(resource("c"))
	waitFor(t, "third delta", func() bool { return len(tun.generations()) == 2 })
	if got := tun.generations(); got[0] != 1 || got[1] != 3 {
		t.Errorf("generations sent = %v, want [1 3]", got)
	}

	cancel()
	if err := <-done; err != nil {
		t.Errorf("flushLoop returned %v", err)
	}
}

func TestNewWatcher(t *testing.T) {
	t.Parallel()
	w, err := newWatcher(&rest.Config{Host: "https://127.0.0.1:1"}, observe.NewState(), []string{"configmap"}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if w.Dynamic == nil || w.Metadata == nil || w.Discovery == nil || len(w.Kinds) == 0 || w.Sink == nil {
		t.Errorf("watcher not fully configured: %+v", w)
	}
	for _, k := range w.Kinds {
		if k.Kind == "ConfigMap" {
			t.Error("excluded kind ConfigMap is watched")
		}
	}
	if _, err := newWatcher(&rest.Config{Host: "::bad::"}, observe.NewState(), nil, slog.New(slog.DiscardHandler)); err == nil {
		t.Error("newWatcher accepted a bad host")
	}
	if _, err := newWatcher(&rest.Config{Host: "https://h"}, observe.NewState(), []string{"Secret"}, slog.New(slog.DiscardHandler)); !errors.Is(err, observe.ErrUnknownKind) {
		t.Errorf("unknown kind: err = %v", err)
	}
}

func TestClusterWatcherOutsideCluster(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	if _, err := clusterWatcher(observe.NewState(), nil, slog.New(slog.DiscardHandler)); err == nil {
		t.Error("clusterWatcher succeeded outside a cluster")
	}
}

func TestWaitSynced(t *testing.T) {
	t.Parallel()
	log := slog.New(slog.DiscardHandler)
	var calls int
	waitSynced(t.Context(), func() bool { calls++; return calls > 2 }, time.Minute, log)
	if calls != 3 {
		t.Errorf("synced polled %d times, want 3", calls)
	}
	start := time.Now()
	waitSynced(t.Context(), func() bool { return false }, 150*time.Millisecond, log)
	if d := time.Since(start); d < 150*time.Millisecond || d > 5*time.Second {
		t.Errorf("timed out after %v, want ~150ms", d)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	waitSynced(ctx, func() bool { return false }, time.Hour, log) // returns at once
}
