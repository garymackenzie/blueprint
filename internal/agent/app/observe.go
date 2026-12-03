package app

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/observe"
	"github.com/garymackenzie/blueprint/internal/agent/observe/k8s"
)

// flushInterval is how often observed changes are sent to the hub. Changes
// to one object within it coalesce into one.
const flushInterval = time.Second

// clusterWatcher returns a watcher of the cluster the agent runs in,
// feeding state, using the pod's service account (read-only RBAC from the
// Helm chart).
func clusterWatcher(state *observe.State, exclude []string, log *slog.Logger) (*k8s.Watcher, error) {
	cfg, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("cluster agent: loading in-cluster Kubernetes config: %w", err)
	}
	return newWatcher(cfg, state, exclude, log)
}

func newWatcher(cfg *rest.Config, state *observe.State, exclude []string, log *slog.Logger) (*k8s.Watcher, error) {
	all := observe.DefaultKinds()
	kinds, err := observe.SelectKinds(all, exclude)
	if err != nil {
		return nil, err
	}
	cfg = rest.CopyConfig(cfg)
	cfg.UserAgent = "blueprint-agent"
	cfg.QPS, cfg.Burst = 5, 10 // a few lists at start, then watches only
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("creating Kubernetes client: %w", err)
	}
	md, err := metadata.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("creating Kubernetes metadata client: %w", err)
	}
	disc, err := newHTTPDiscovery(cfg)
	if err != nil {
		return nil, err
	}
	return &k8s.Watcher{
		Dynamic: dyn, Metadata: md, Discovery: disc,
		Kinds: kinds, Excluded: observe.ExcludedKinds(all, kinds), Sink: &observe.Summarizer{State: state}, Log: log,
	}, nil
}

// initialSyncTimeout bounds how long the tunnel waits for the cluster's
// initial lists before connecting anyway (a huge or slow cluster).
const initialSyncTimeout = 2 * time.Minute

// waitSynced returns once synced reports true, after timeout or when ctx
// ends.
func waitSynced(ctx context.Context, synced func() bool, timeout time.Duration, log *slog.Logger) {
	const poll = 100 * time.Millisecond
	deadline := time.Now().Add(timeout)
	t := time.NewTicker(poll)
	defer t.Stop()
	for !synced() {
		if time.Now().After(deadline) {
			log.WarnContext(ctx, "cluster not fully listed yet; connecting to the hub anyway", "waited", timeout)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
	log.InfoContext(ctx, "cluster listed")
}

// flusher is the observed state's outgoing side (observe.State).
type flusher interface {
	Flush() *agentv1.StateDelta
}

// sender is the tunnel (tunnel.Client).
type sender interface {
	Connected() bool
	Send(ctx context.Context, f *agentv1.Frame) error
}

// flushLoop sends observed changes to the hub as deltas every interval
// while the tunnel is up; while it is down, changes keep coalescing and the
// snapshot on reconnect carries them. A delta lost to a failed send leaves
// a generation gap, which the hub repairs with a resync (ADR-0010).
func flushLoop(ctx context.Context, st flusher, tun sender, every time.Duration, log *slog.Logger) error {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
		if !tun.Connected() {
			continue
		}
		for d := st.Flush(); d != nil; d = st.Flush() {
			if err := tun.Send(ctx, &agentv1.Frame{Body: &agentv1.Frame_Delta{Delta: d}}); err != nil {
				log.DebugContext(ctx, "sending state delta; the hub will resync", "generation", d.GetGeneration(), "err", err)
				break
			}
		}
	}
}
