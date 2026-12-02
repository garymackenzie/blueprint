package app

import (
	"context"
	"log/slog"
	"testing"

	"k8s.io/client-go/rest"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/config"
	"github.com/garymackenzie/blueprint/internal/agent/elect"
)

func TestLeaderElectorSetup(t *testing.T) {
	t.Parallel()
	log := slog.New(slog.DiscardHandler)
	for name, cfg := range map[string]config.Config{
		"off":        {Mode: agentv1.AgentMode_AGENT_MODE_CLUSTER},
		"node agent": {Mode: agentv1.AgentMode_AGENT_MODE_NODE, LeaderElection: true},
	} {
		e, err := leaderElector(cfg, true, log)
		if e != nil || err != nil {
			t.Fatalf("%s: elector %v, %v", name, e, err)
		}
	}
	if e, err := leaderElector(config.Config{Mode: agentv1.AgentMode_AGENT_MODE_CLUSTER, LeaderElection: true}, false, log); e != nil || err != nil {
		t.Fatalf("without a hub: %v %v", e, err)
	}

	// Without an elector the hub connection just runs.
	var none *hubElector
	ran := false
	if err := none.run(t.Context(), func(context.Context) error { ran = true; return nil }); err != nil || !ran {
		t.Fatalf("direct run: %v %v", ran, err)
	}

	cfg := config.Config{Mode: agentv1.AgentMode_AGENT_MODE_CLUSTER, LeaderElection: true, LeaseName: "bp-agent-relay", PodName: "agent-7f9", PodNamespace: "blueprint-system"}
	h, err := newHubElector(cfg, &rest.Config{Host: "https://127.0.0.1:1"}, log)
	if err != nil {
		t.Fatal(err)
	}
	leases, ok := h.e.Client.(elect.DynamicLeases)
	if !ok || leases.Namespace != "blueprint-system" || leases.Name != "bp-agent-relay" || h.e.Identity != "agent-7f9" {
		t.Fatalf("elector %+v", h.e)
	}
}
