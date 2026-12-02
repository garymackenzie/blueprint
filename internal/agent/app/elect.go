package app

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/config"
	"github.com/garymackenzie/blueprint/internal/agent/elect"
)

// serviceAccountNamespace is where Kubernetes tells a pod its namespace.
const serviceAccountNamespace = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

// hubElector runs the hub connection, under a Kubernetes Lease when the
// cluster agent elects a leader among its replicas (ADR-0019 §4).
type hubElector struct{ e *elect.Elector }

// run runs hub: directly without an elector, else while leader.
func (h *hubElector) run(ctx context.Context, hub func(context.Context) error) error {
	if h == nil || h.e == nil {
		return hub(ctx)
	}
	return h.e.Run(ctx, hub)
}

// leaderElector returns the cluster agent's elector, or nil when leader
// election is off, the agent has no hub, or it is a node agent.
func leaderElector(cfg config.Config, withHub bool, log *slog.Logger) (*hubElector, error) {
	if !withHub || !cfg.LeaderElection || cfg.Mode != agentv1.AgentMode_AGENT_MODE_CLUSTER {
		return nil, nil //nolint:nilnil // no election: the hub connection runs directly
	}
	rc, err := rest.InClusterConfig()
	if err != nil {
		return nil, fmt.Errorf("leader election: loading in-cluster Kubernetes config: %w", err)
	}
	return newHubElector(cfg, rc, log)
}

func newHubElector(cfg config.Config, rc *rest.Config, log *slog.Logger) (*hubElector, error) {
	rc = rest.CopyConfig(rc)
	rc.UserAgent = "blueprint-agent"
	dyn, err := dynamic.NewForConfig(rc)
	if err != nil {
		return nil, fmt.Errorf("leader election: creating Kubernetes client: %w", err)
	}
	ns := cfg.PodNamespace
	if ns == "" {
		raw, rerr := os.ReadFile(serviceAccountNamespace)
		if rerr != nil {
			return nil, fmt.Errorf("leader election: the pod's namespace (set BP_POD_NAMESPACE): %w", rerr)
		}
		ns = strings.TrimSpace(string(raw))
	}
	name := cfg.PodName
	if name == "" {
		if name, err = os.Hostname(); err != nil {
			return nil, fmt.Errorf("leader election: the pod's name (set BP_POD_NAME): %w", err)
		}
	}
	log.Info("leader election on", "lease", ns+"/"+cfg.LeaseName, "identity", name)
	return &hubElector{e: &elect.Elector{
		Client:   elect.DynamicLeases{Client: dyn, Namespace: ns, Name: cfg.LeaseName},
		Identity: name, Log: log,
	}}, nil
}
