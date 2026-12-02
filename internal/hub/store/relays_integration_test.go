//go:build integration

package store

import (
	"context"
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/inventory"
)

func TestRelayRecords(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	inv := &Inventory{Pool: migratedRegistrations(t).Pool, Now: func() time.Time { return now }}
	seedFleet(t, inv, 2, now)
	r := &Relays{Pool: inv.Pool}
	relay := &agentv1.Identity{Fleet: "edge", Site: "site-00002", Cluster: "k3s"}
	node := &agentv1.Identity{Fleet: "edge", Site: "site-00002", Cluster: "k3s", Node: "node-1"}

	d, err := inv.Site(ctx, inventory.Scope{}, "edge", "site-00002")
	if err != nil || d.Relay != nil || d.Agents[0].Path != "" || d.Agents[0].Via != nil {
		t.Fatalf("before any relay: %+v %v", d, err)
	}
	if err = r.SetPath(ctx, relay, agentv1.AgentMode_AGENT_MODE_CLUSTER, PathRelayed, relay); err != nil {
		t.Fatal(err)
	}
	if err = r.SetPath(ctx, node, agentv1.AgentMode_AGENT_MODE_NODE, PathRelayed, relay); err != nil {
		t.Fatal(err)
	}
	if err = r.SetSiteRelay(ctx, "edge", "site-00002", SiteRelay{Relay: relay, Mode: agentv1.AgentMode_AGENT_MODE_CLUSTER, Trust: "blind", Epoch: 20, Since: now}); err != nil {
		t.Fatal(err)
	}
	// An older assignment arriving late (another replica) doesn't win.
	if err = r.SetSiteRelay(ctx, "edge", "site-00002", SiteRelay{Trust: "blind", Epoch: 10, Since: now}); err != nil {
		t.Fatal(err)
	}
	d, err = inv.Site(ctx, inventory.Scope{}, "edge", "site-00002")
	if err != nil {
		t.Fatal(err)
	}
	if d.Relay == nil || d.Relay.Agent.Cluster != "k3s" || d.Relay.Agent.Node != "" || d.Relay.Mode != "cluster" || d.Relay.Trust != "blind" || d.Relay.Epoch != 20 || d.Relay.Lost {
		t.Fatalf("site relay %+v", d.Relay)
	}
	for _, a := range d.Agents {
		if a.Path != PathRelayed || a.Via == nil || a.Via.Cluster != "k3s" || a.Via.Node != "" {
			t.Fatalf("agent %s/%s: path %q via %+v", a.Cluster, a.Node, a.Path, a.Via)
		}
	}
	// The relay is lost, then the node goes direct.
	if err = r.SetSiteRelay(ctx, "edge", "site-00002", SiteRelay{Relay: relay, Mode: agentv1.AgentMode_AGENT_MODE_CLUSTER, Trust: "blind", Epoch: 20, Since: now, LostAt: now}); err != nil {
		t.Fatal(err)
	}
	if err = r.SetPath(ctx, node, agentv1.AgentMode_AGENT_MODE_NODE, PathDirect, nil); err != nil {
		t.Fatal(err)
	}
	d, _ = inv.Site(ctx, inventory.Scope{}, "edge", "site-00002")
	if !d.Relay.Lost {
		t.Fatal("lost relay not shown")
	}
	for _, a := range d.Agents {
		if a.Node == "node-1" && (a.Path != PathDirect || a.Via != nil) {
			t.Fatalf("direct node: %q %+v", a.Path, a.Via)
		}
	}
	if err = r.SetPath(ctx, node, agentv1.AgentMode_AGENT_MODE_NODE, "sideways", nil); err == nil {
		t.Fatal("unknown path accepted")
	}
}
