package scale

import (
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/sim"
)

func TestHubAgentID(t *testing.T) {
	t.Parallel()
	node := &agentv1.Identity{Fleet: "f", Site: "s", Cluster: "edge-1", Node: "node-1"}
	cluster := &agentv1.Identity{Fleet: "f", Site: "s", Cluster: "edge-1"}
	if got := HubAgentID(node); got != "f/s/edge-1/node-1" {
		t.Errorf("node agent %q: TunnelSink lists nodes in the inventory with their cluster", got)
	}
	if got := HubAgentID(cluster); got != "f/s/edge-1/" {
		t.Errorf("cluster agent %q", got)
	}
}

func TestInSync(t *testing.T) {
	t.Parallel()
	a := sim.NewFleet("f", 1, 1).Sites[0].Agents()[0]
	gen, hash := a.Version()
	same := Stored{Known: true, Generation: gen, Hash: hash, LastFullSync: time.Now()}
	if !InSync(a, same, true) {
		t.Fatal("identical state not in sync")
	}
	other := append([]byte(nil), hash...)
	other[0] ^= 1
	for name, st := range map[string]Stored{
		"unknown":        {Generation: gen, Hash: hash},
		"behind":         {Known: true, Generation: gen + 1, Hash: hash},
		"other hash":     {Known: true, Generation: gen, Hash: other},
		"resync pending": {Known: true, Generation: gen, Hash: hash, ResyncPending: true},
	} {
		if InSync(a, st, true) {
			t.Errorf("%s: reported in sync", name)
		}
	}
	if InSync(a, same, false) {
		t.Error("agent the hub doesn't hold reported in sync")
	}
}
