package app

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/gateway"
	"github.com/garymackenzie/blueprint/internal/hub/relays"
	"github.com/garymackenzie/blueprint/internal/hub/store"
)

// relayRecorder records the SiteRelay frames sent to each agent.
type relayRecorder struct {
	mu    sync.Mutex
	last  map[string]*agentv1.SiteRelay
	sent  int
	trust map[string]agentv1.RelayTrust
}

func (r *relayRecorder) Send(_ context.Context, id *agentv1.Identity, f *agentv1.Frame) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.last == nil {
		r.last = map[string]*agentv1.SiteRelay{}
	}
	r.last[store.AgentKey(id)] = f.GetSiteRelay()
	r.sent++
	return nil
}

func (r *relayRecorder) SetRelayTrust(_ context.Context, id *agentv1.Identity, trust agentv1.RelayTrust) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.trust == nil {
		r.trust = map[string]agentv1.RelayTrust{}
	}
	r.trust[store.AgentKey(id)] = trust
}

func (r *relayRecorder) trustOf(id *agentv1.Identity) agentv1.RelayTrust {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.trust[store.AgentKey(id)]
}

func (r *relayRecorder) of(id *agentv1.Identity) *agentv1.SiteRelay {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.last[store.AgentKey(id)]
}

func relayConn(id *agentv1.Identity, mode agentv1.AgentMode, since time.Time, relay bool, addrs ...string) gateway.Conn {
	h := &agentv1.Hello{Mode: mode, RelayAddresses: addrs}
	if relay {
		h.Capabilities = []string{"mcp", "relay"}
	}
	return gateway.Conn{Identity: id, Mode: mode, SessionID: "s-" + store.AgentKey(id), Since: since, Hello: h}
}

func TestRelayAssignment(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rec := &relayRecorder{}
	a := newRelayAssigner(&relays.MemoryStore{}, rec, relays.Policy{Grace: 30 * time.Second, ReturnAfter: 2 * time.Minute}, slog.New(slog.DiscardHandler))
	now := time.Unix(1_800_000_000, 0)
	a.now = func() time.Time { return now }
	clusterID := &agentv1.Identity{Fleet: "f", Site: "s", Cluster: "c"}
	n1ID := &agentv1.Identity{Fleet: "f", Site: "s", Cluster: "c", Node: "n1"}
	n2ID := &agentv1.Identity{Fleet: "f", Site: "s", Cluster: "c", Node: "n2"}
	cluster := relayConn(clusterID, agentv1.AgentMode_AGENT_MODE_CLUSTER, now, true, "10.0.0.1:8444")
	n1 := relayConn(n1ID, agentv1.AgentMode_AGENT_MODE_NODE, now.Add(-time.Hour), true, "10.0.0.11:8444")
	n2 := relayConn(n2ID, agentv1.AgentMode_AGENT_MODE_NODE, now, false)

	// Agents connect before any relay: nothing to tell them yet.
	a.agentConnected(ctx, cluster)
	a.agentConnected(ctx, n2)
	if rec.sent != 0 {
		t.Fatalf("sent %d SiteRelays before any assignment", rec.sent)
	}
	// The cluster agent's relay tunnel comes up: it becomes the relay, and
	// every agent at the site hears so.
	a.relayChanged(ctx, cluster, true)
	if sr := rec.of(n2ID); sr.GetRelay().GetCluster() != "c" || sr.GetAddresses()[0] != "10.0.0.1:8444" || sr.GetYouAreRelay() {
		t.Fatalf("n2 told %v", sr)
	}
	if sr := rec.of(clusterID); !sr.GetYouAreRelay() || sr.GetTrust() != agentv1.RelayTrust_RELAY_TRUST_BLIND {
		t.Fatalf("cluster told %v", sr)
	}
	epoch := rec.of(n2ID).GetEpoch()
	// A late joiner is told on connect.
	a.agentConnected(ctx, n1)
	if rec.of(n1ID).GetEpoch() != epoch {
		t.Fatalf("n1 told %v", rec.of(n1ID))
	}
	if err := a.allowRelay(ctx, n1); !errors.Is(err, errNotRelay) {
		t.Fatalf("unassigned node may relay: %v", err)
	}
	if err := a.allowRelay(ctx, cluster); err != nil {
		t.Fatalf("cluster agent refused: %v", err)
	}

	// Kubernetes goes down: the cluster relay disappears; within the grace
	// period nothing moves, after it the node agent that offers takes over.
	a.relayChanged(ctx, cluster, false)
	a.agentDisconnected(ctx, cluster)
	now = now.Add(10 * time.Second)
	a.sweep(ctx)
	if rec.of(n2ID).GetEpoch() != epoch {
		t.Fatal("relay moved within the grace period")
	}
	now = now.Add(30 * time.Second)
	a.sweep(ctx)
	if sr := rec.of(n2ID); sr.GetRelay().GetNode() != "n1" || sr.GetEpoch() <= epoch || sr.GetRelayMode() != agentv1.AgentMode_AGENT_MODE_NODE {
		t.Fatalf("after grace n2 told %v", sr)
	}
	if !rec.of(n1ID).GetYouAreRelay() {
		t.Fatal("n1 not told it is the relay")
	}
	if err := a.allowRelay(ctx, n1); err != nil {
		t.Fatalf("assigned node refused: %v", err)
	}
	if err := a.allowRelay(ctx, n2); !errors.Is(err, errNotRelay) {
		t.Fatalf("other node allowed: %v", err)
	}
	nodeEpoch := rec.of(n2ID).GetEpoch()

	// Kubernetes is back: the cluster agent takes the role back only after
	// it has been up for two minutes.
	cluster.Since = now
	a.agentConnected(ctx, cluster)
	a.relayChanged(ctx, cluster, true)
	if rec.of(n2ID).GetEpoch() != nodeEpoch {
		t.Fatal("cluster agent took the role back at once")
	}
	now = now.Add(2*time.Minute + time.Second)
	a.sweep(ctx)
	if sr := rec.of(n2ID); sr.GetRelay().GetCluster() != "c" || sr.GetRelay().GetNode() != "" || sr.GetEpoch() <= nodeEpoch {
		t.Fatalf("after return n2 told %v", sr)
	}
	if rec.of(n1ID).GetYouAreRelay() {
		t.Fatal("n1 still told it is the relay")
	}

	// Everyone leaves: the site is forgotten.
	for _, c := range []gateway.Conn{n1, n2, cluster} {
		a.agentDisconnected(ctx, c)
	}
	a.relayChanged(ctx, cluster, false)
	now = now.Add(time.Minute)
	a.sweep(ctx)
	a.sweep(ctx)
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.sites) != 0 {
		t.Fatalf("sites left: %v", a.sites)
	}
}

func TestRelayEventsPassThrough(t *testing.T) {
	t.Parallel()
	var cfg gateway.Config
	a := withRelays(&cfg, relays.Policy{}, nil, slog.New(slog.DiscardHandler))
	a.gw = &relayRecorder{}
	if cfg.OnRelay == nil || cfg.AllowRelay == nil {
		t.Fatal("hooks not installed")
	}
	id := &agentv1.Identity{Fleet: "f", Site: "s", Node: "n"}
	c := relayConn(id, agentv1.AgentMode_AGENT_MODE_NODE, time.Now(), false)
	cfg.Events.Connected(context.Background(), c)
	cfg.Events.Disconnected(context.Background(), c, "bye")
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.sites) != 0 {
		t.Fatal("site kept after its only agent left")
	}
}

func TestSiteRelayFrame(t *testing.T) {
	t.Parallel()
	if f := siteRelayFrame(relays.Assignment{Epoch: 9}, &agentv1.Identity{}, agentv1.RelayTrust_RELAY_TRUST_BLIND); f.GetSiteRelay().GetRelay() != nil || f.GetSiteRelay().GetEpoch() != 9 {
		t.Fatalf("no relay: %v", f)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rec := &relayRecorder{}
	a := newRelayAssigner(&relays.MemoryStore{}, rec, relays.Policy{}, slog.New(slog.DiscardHandler))
	a.send(ctx, notice{to: []*agentv1.Identity{{}}}) // epoch 0: nothing sent
	if err := a.Run(ctx); err != nil || rec.sent != 0 {
		t.Fatalf("run: %v, sent %d", err, rec.sent)
	}
}

// fakeRecords records what the assigner stores for the UI.
type fakeRecords struct {
	mu    sync.Mutex
	paths map[string]string
	sites []store.SiteRelay
}

func (f *fakeRecords) SetPath(_ context.Context, id *agentv1.Identity, _ agentv1.AgentMode, path string, via *agentv1.Identity) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.paths == nil {
		f.paths = map[string]string{}
	}
	f.paths[store.AgentKey(id)] = path + " " + identityLabel(via)
	return nil
}

func (f *fakeRecords) SetSiteRelay(_ context.Context, _, _ string, sr store.SiteRelay) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sites = append(f.sites, sr)
	return errors.New("database down") // logged, not fatal
}

func TestRelayRecordsForTheUI(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rec := &fakeRecords{}
	a := newRelayAssigner(&relays.MemoryStore{}, &relayRecorder{}, relays.Policy{}, slog.New(slog.DiscardHandler))
	a.records = rec
	clusterID := &agentv1.Identity{Fleet: "f", Site: "s", Cluster: "c"}
	nodeID := &agentv1.Identity{Fleet: "f", Site: "s", Cluster: "c", Node: "n"}
	cluster := relayConn(clusterID, agentv1.AgentMode_AGENT_MODE_CLUSTER, time.Now(), true, "10.0.0.1:8444")
	node := relayConn(nodeID, agentv1.AgentMode_AGENT_MODE_NODE, time.Now(), false)
	node.Via = clusterID
	a.agentConnected(ctx, cluster)
	a.relayChanged(ctx, cluster, true)
	a.agentConnected(ctx, node)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.paths[store.AgentKey(clusterID)] != "direct none" || rec.paths[store.AgentKey(nodeID)] != "relayed f/s/c/" {
		t.Fatalf("paths %v", rec.paths)
	}
	if len(rec.sites) != 1 || !relays.Same(rec.sites[0].Relay, clusterID) || rec.sites[0].Trust != "blind" {
		t.Fatalf("site relays %+v", rec.sites)
	}
}

func TestRelayAssignmentAcrossReplicas(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	shared := &relays.MemoryStore{} // stands in for the NATS bucket
	now := time.Unix(1_800_000_000, 0)
	var remote atomic.Bool
	var announced []string
	newReplica := func(rec *relayRecorder) *relayAssigner {
		a := newRelayAssigner(shared, rec, relays.Policy{Grace: 30 * time.Second}, slog.New(slog.DiscardHandler))
		a.now = func() time.Time { return now }
		a.remoteUp = func(context.Context, *agentv1.Identity) bool { return remote.Load() }
		a.announce = func(fleet, site string) error { announced = append(announced, fleet+"/"+site); return nil }
		a.shared = true
		return a
	}
	recA, recB := &relayRecorder{}, &relayRecorder{}
	a, b := newReplica(recA), newReplica(recB)
	clusterID := &agentv1.Identity{Fleet: "f", Site: "s", Cluster: "c"}
	nodeID := &agentv1.Identity{Fleet: "f", Site: "s", Cluster: "c", Node: "n"}
	cluster := relayConn(clusterID, agentv1.AgentMode_AGENT_MODE_CLUSTER, now, true, "10.0.0.1:8444")

	// Replica A holds the relay and decides; B holds a node agent.
	a.agentConnected(ctx, cluster)
	a.relayChanged(ctx, cluster, true)
	if len(announced) != 1 || announced[0] != "f/s" {
		t.Fatalf("announced %v", announced)
	}
	remote.Store(true)
	b.agentConnected(ctx, relayConn(nodeID, agentv1.AgentMode_AGENT_MODE_NODE, now, false))
	if sr := recB.of(nodeID); sr.GetRelay().GetCluster() != "c" {
		t.Fatalf("node on B told %v", sr)
	}
	// B doesn't hold the relay but sees it connected elsewhere: no grace.
	now = now.Add(time.Minute)
	b.sweep(ctx)
	b.agentDisconnected(ctx, relayConn(&agentv1.Identity{Fleet: "f", Site: "s", Node: "x"}, agentv1.AgentMode_AGENT_MODE_NODE, now, false))
	if asg, _, _ := shared.Get(ctx, "f", "s"); !asg.LostAt.IsZero() {
		t.Fatal("B started the grace period for a relay connected elsewhere")
	}
	// An announcement from another replica reaches B's agents.
	recB.mu.Lock()
	recB.last = nil
	recB.mu.Unlock()
	b.announced(ctx, "f", "s")
	b.announced(ctx, "f", "elsewhere") // no agents here: nothing to do
	if sr := recB.of(nodeID); sr.GetRelay().GetCluster() != "c" {
		t.Fatalf("after announcement B's node told %v", sr)
	}
}

func TestTrustedRelays(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rec := &relayRecorder{}
	records := &fakeRecords{}
	a := newRelayAssigner(&relays.MemoryStore{}, rec, relays.Policy{Grace: time.Second}, slog.New(slog.DiscardHandler))
	a.records = records
	now := time.Unix(1_800_000_000, 0)
	a.now = func() time.Time { return now }
	var trustMode atomic.Value
	trustMode.Store(store.TrustTrusted)
	a.fleetTrust = func(context.Context, string) (string, error) { return trustMode.Load().(string), nil }
	clusterID := &agentv1.Identity{Fleet: "f", Site: "s", Cluster: "c"}
	nodeID := &agentv1.Identity{Fleet: "f", Site: "s", Cluster: "c", Node: "n"}
	cluster := relayConn(clusterID, agentv1.AgentMode_AGENT_MODE_CLUSTER, now, true, "10.0.0.1:8444")
	node := relayConn(nodeID, agentv1.AgentMode_AGENT_MODE_NODE, now, true, "10.0.0.2:8444")

	if got := a.trustAtConnect(ctx, cluster); got != agentv1.RelayTrust_RELAY_TRUST_BLIND {
		t.Fatalf("unassigned relay granted %v", got)
	}
	a.agentConnected(ctx, cluster)
	a.relayChanged(ctx, cluster, true)
	if rec.trustOf(clusterID) != agentv1.RelayTrust_RELAY_TRUST_TRUSTED || rec.of(clusterID).GetTrust() != agentv1.RelayTrust_RELAY_TRUST_TRUSTED {
		t.Fatalf("trusted fleet's cluster relay: granted %v, told %v", rec.trustOf(clusterID), rec.of(clusterID))
	}
	if got := a.trustAtConnect(ctx, cluster); got != agentv1.RelayTrust_RELAY_TRUST_TRUSTED {
		t.Fatalf("assigned relay at reconnect granted %v", got)
	}
	records.mu.Lock()
	if records.sites[len(records.sites)-1].Trust != store.TrustTrusted {
		t.Fatalf("recorded %+v", records.sites)
	}
	records.mu.Unlock()
	vouched := node
	vouched.Via, vouched.Vouched = clusterID, true
	a.agentConnected(ctx, vouched)
	records.mu.Lock()
	if records.paths[store.AgentKey(nodeID)] != "vouched f/s/c/" {
		t.Fatalf("path %v", records.paths)
	}
	records.mu.Unlock()

	// The fleet goes back to blind: applied at once on this replica.
	trustMode.Store(store.TrustBlind)
	a.trustChanged(ctx, "f")
	if rec.trustOf(clusterID) != agentv1.RelayTrust_RELAY_TRUST_BLIND || rec.of(nodeID).GetTrust() != agentv1.RelayTrust_RELAY_TRUST_BLIND {
		t.Fatalf("after going blind: granted %v, told %v", rec.trustOf(clusterID), rec.of(nodeID))
	}

	// A node agent relay is never trusted, whatever the fleet says.
	trustMode.Store(store.TrustTrusted)
	a.trustChanged(ctx, "f")
	a.relayChanged(ctx, cluster, false)
	a.agentDisconnected(ctx, cluster)
	now = now.Add(2 * time.Second)
	a.sweep(ctx)
	a.sweep(ctx)
	if sr := rec.of(nodeID); sr.GetRelay().GetNode() != "n" || sr.GetTrust() != agentv1.RelayTrust_RELAY_TRUST_BLIND {
		t.Fatalf("node relay: told %v", sr)
	}

	// Several replicas without a shared store: never trusted.
	b := newRelayAssigner(&relays.MemoryStore{}, &relayRecorder{}, relays.Policy{}, slog.New(slog.DiscardHandler))
	b.multi, b.fleetTrust = true, a.fleetTrust
	if got := b.trustFor(ctx, relays.Assignment{Relay: clusterID, Mode: agentv1.AgentMode_AGENT_MODE_CLUSTER}); got != agentv1.RelayTrust_RELAY_TRUST_BLIND {
		t.Fatalf("unshared replicas trusted a relay: %v", got)
	}
	b.fleetTrust = func(context.Context, string) (string, error) { return "", errors.New("db down") }
	b.multi = false
	if got := b.trustFor(ctx, relays.Assignment{Relay: clusterID, Mode: agentv1.AgentMode_AGENT_MODE_CLUSTER}); got != agentv1.RelayTrust_RELAY_TRUST_BLIND {
		t.Fatalf("trust unreadable: %v", got)
	}
}
