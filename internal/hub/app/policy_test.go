package app

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/agent/tools"
	"github.com/garymackenzie/blueprint/internal/hub/gateway"
	"github.com/garymackenzie/blueprint/internal/hub/server"
	"github.com/garymackenzie/blueprint/internal/hub/store"
)

type fakePolicyStore struct {
	mu   sync.Mutex
	eff  map[string]store.EffectivePolicy
	caps map[string][]string
	err  error
}

func (f *fakePolicyStore) Effective(_ context.Context, id *agentv1.Identity) (store.EffectivePolicy, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.eff[store.AgentKey(id)], f.err
}

func (f *fakePolicyStore) Fleet(_ context.Context, fleet string) ([]store.ToolPolicy, uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []store.ToolPolicy
	var version uint64
	for _, e := range f.eff {
		version = max(version, e.Version)
		if e.Policy != nil && e.Policy.Scope.Fleet == fleet {
			out = append(out, *e.Policy)
		}
	}
	return out, version, f.err
}

func (f *fakePolicyStore) SetCapabilities(_ context.Context, id *agentv1.Identity, _ agentv1.AgentMode, caps []string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.caps[store.AgentKey(id)] = caps
	return f.err
}

// policyAgents is a fake gateway whose agents are real agent tool servers.
type policyAgents struct {
	conns  []gateway.Conn
	agents map[string]*tools.Server
	sent   int
}

func (p *policyAgents) Send(ctx context.Context, id *agentv1.Identity, f *agentv1.Frame) error {
	a := p.agents[store.AgentKey(id)]
	if a == nil {
		return gateway.ErrNotConnected
	}
	p.sent++
	a.HandleFrame(ctx, f)
	return nil
}

func (p *policyAgents) Agents() []gateway.Conn { return p.conns }

type noArgsT struct{}

func roTool(name string) tools.Tool {
	return tools.Tool{Name: name, Class: tools.ReadOnly, Add: func(s *mcp.Server) {
		mcp.AddTool(s, &mcp.Tool{Name: name}, func(context.Context, *mcp.CallToolRequest, noArgsT) (*mcp.CallToolResult, map[string]any, error) {
			return nil, map[string]any{}, nil
		})
	}}
}

type recordingEvents struct{ connected, disconnected int }

func (r *recordingEvents) Connected(context.Context, gateway.Conn)            { r.connected++ }
func (r *recordingEvents) Disconnected(context.Context, gateway.Conn, string) { r.disconnected++ }

func TestPolicyDelivery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	lyon := &agentv1.Identity{Fleet: "retail", Site: "lyon", Cluster: "edge"}
	paris := &agentv1.Identity{Fleet: "retail", Site: "paris", Cluster: "edge"}
	lab := &agentv1.Identity{Fleet: "lab", Site: "bench", Cluster: "k3s"}
	fs := &fakePolicyStore{eff: map[string]store.EffectivePolicy{}, caps: map[string][]string{}}
	agents := &policyAgents{agents: map[string]*tools.Server{}}
	for _, id := range []*agentv1.Identity{lyon, paris, lab} {
		srv, err := tools.New(tools.Config{Tools: []tools.Tool{roTool("get_logs"), roTool("get_events")}, Send: func(context.Context, *agentv1.McpMessage) error { return nil }})
		if err != nil {
			t.Fatal(err)
		}
		agents.agents[store.AgentKey(id)] = srv
		agents.conns = append(agents.conns, gateway.Conn{Identity: id})
	}
	pusher := &policyPusher{store: fs, gw: agents, log: slog.New(slog.DiscardHandler)}
	inner := &recordingEvents{}
	events := policyEvents{Events: inner, pusher: pusher}

	// On connect: capabilities recorded, policy sent.
	fs.eff[store.AgentKey(lyon)] = store.EffectivePolicy{Version: 3, Policy: &store.ToolPolicy{
		Scope: store.PolicyScope{Fleet: "retail", Site: "lyon", Cluster: "edge"}, DisabledTools: []string{"get_logs"},
	}}
	events.Connected(ctx, gateway.Conn{Identity: lyon, Mode: agentv1.AgentMode_AGENT_MODE_CLUSTER, Hello: &agentv1.Hello{Capabilities: []string{"mcp", "mcp.write-locked"}}})
	if inner.connected != 1 {
		t.Fatal("inner events not told")
	}
	events.Disconnected(ctx, gateway.Conn{Identity: lyon}, "bye")
	if inner.disconnected != 1 {
		t.Fatal("disconnect not passed on")
	}
	if diff := cmp.Diff([]string{"mcp", "mcp.write-locked"}, fs.caps[store.AgentKey(lyon)]); diff != "" {
		t.Fatalf("capabilities (-want +got):\n%s", diff)
	}
	if diff := cmp.Diff([]string{"get_events"}, agents.agents[store.AgentKey(lyon)].Exposed()); diff != "" {
		t.Fatalf("lyon tools (-want +got):\n%s", diff)
	}

	// A change for the retail fleet reaches retail's agents, not lab's.
	fs.eff[store.AgentKey(paris)] = store.EffectivePolicy{Version: 4, Policy: &store.ToolPolicy{
		Scope: store.PolicyScope{Fleet: "retail", Site: "paris"}, DisabledTools: []string{"get_events"},
	}}
	fs.eff[store.AgentKey(lab)] = store.EffectivePolicy{Version: 4, Policy: &store.ToolPolicy{
		Scope: store.PolicyScope{Fleet: "lab"}, DisabledTools: []string{"get_logs", "get_events"},
	}}
	changes := policyChanges{pusher: pusher, log: pusher.log}
	agents.sent = 0
	changes.Changed(ctx, "retail")
	if agents.sent != 2 {
		t.Fatalf("sent %d policies, want 2 (retail's agents)", agents.sent)
	}
	if diff := cmp.Diff([]string{"get_logs"}, agents.agents[store.AgentKey(paris)].Exposed()); diff != "" {
		t.Fatalf("paris tools (-want +got):\n%s", diff)
	}
	if got := agents.agents[store.AgentKey(lab)].Exposed(); len(got) != 2 {
		t.Fatalf("lab got a retail change: %v", got)
	}

	// With NATS, a change is announced instead (every replica pushes).
	var announced []string
	withBus := policyChanges{publish: func(f string) error { announced = append(announced, f); return nil }, pusher: pusher, log: pusher.log}
	agents.sent = 0
	withBus.Changed(ctx, "lab")
	if agents.sent != 0 || len(announced) != 1 || announced[0] != "lab" {
		t.Fatalf("announced %v, sent %d", announced, agents.sent)
	}
	failing := policyChanges{publish: func(string) error { return errors.New("nats down") }, pusher: pusher, log: pusher.log}
	failing.Changed(ctx, "lab") // logged; agents catch up on reconnect

	// A store failure leaves the agent with what it has.
	fs.err = errors.New("db down")
	events.Connected(ctx, gateway.Conn{Identity: lab, Hello: &agentv1.Hello{}})
	if got := agents.agents[store.AgentKey(lab)].Exposed(); len(got) != 2 {
		t.Fatalf("lab after a store failure: %v", got)
	}
	pusher.pushFleet(ctx, "retail") // a store failure: nothing sent, logged
	// An agent this replica doesn't hold is skipped quietly; a fleet with no
	// agents here reads nothing.
	fs.err = nil
	pusher.send(ctx, &agentv1.Identity{Fleet: "retail", Site: "gone", Cluster: "x"}, store.EffectivePolicy{})
	pusher.pushFleet(ctx, "nobody")
}

func TestPolicyFrame(t *testing.T) {
	t.Parallel()
	def := policyFrame(store.EffectivePolicy{Version: 7}).GetToolPolicy()
	if def.GetVersion() != 7 || len(def.GetDisabledTools()) != 0 || def.GetAllowReadWrite() {
		t.Fatalf("default = %v", def)
	}
	set := policyFrame(store.EffectivePolicy{Version: 8, Policy: &store.ToolPolicy{DisabledTools: []string{"x"}, AllowReadWrite: true}}).GetToolPolicy()
	if set.GetVersion() != 8 || set.GetDisabledTools()[0] != "x" || !set.GetAllowReadWrite() {
		t.Fatalf("set = %v", set)
	}
}

func TestWithPoliciesWrapsEvents(t *testing.T) {
	t.Parallel()
	var gcfg gateway.Config
	p := withPolicies(&gcfg, nil, slog.New(slog.DiscardHandler))
	pe, ok := gcfg.Events.(policyEvents)
	if !ok || pe.pusher != p {
		t.Fatalf("events = %T", gcfg.Events)
	}
	if _, ok := pe.Events.(gateway.LogEvents); !ok {
		t.Fatalf("default inner events = %T", pe.Events)
	}
	inner := &recordingEvents{}
	gcfg = gateway.Config{Events: inner}
	withPolicies(&gcfg, nil, slog.New(slog.DiscardHandler))
	if gcfg.Events.(policyEvents).Events != inner {
		t.Fatal("given events not kept")
	}
}

type fakeAPIStore struct {
	fakePolicyStore
	list    []store.ToolPolicy
	set     store.ToolPolicy
	clearer error
	caps    []string
}

func (f *fakeAPIStore) List(context.Context, []string, string) ([]store.ToolPolicy, error) {
	return f.list, nil
}

func (f *fakeAPIStore) Set(_ context.Context, p store.ToolPolicy) (uint64, error) {
	f.set = p
	return 5, nil
}

func (f *fakeAPIStore) Clear(context.Context, store.PolicyScope, string, string) (uint64, error) {
	return 6, f.clearer
}

func (f *fakeAPIStore) Capabilities(context.Context, *agentv1.Identity) ([]string, error) {
	return f.caps, nil
}

func TestPolicyAPIAdapter(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	id := &agentv1.Identity{Fleet: "retail", Site: "lyon", Cluster: "edge"}
	fs := &fakeAPIStore{
		fakePolicyStore: fakePolicyStore{eff: map[string]store.EffectivePolicy{}, caps: map[string][]string{}},
		list:            []store.ToolPolicy{{Scope: store.PolicyScope{Fleet: "retail", Site: "lyon"}, UpdatedBy: "ana"}},
	}
	api := policyAPI{store: fs, changes: policyChanges{publish: func(string) error { return nil }, log: slog.New(slog.DiscardHandler)}}

	ps, err := api.List(ctx, nil, "")
	if err != nil || len(ps) != 1 || ps[0].Scope.Level != "site" || ps[0].DisabledTools == nil {
		t.Fatalf("list = %+v %v", ps, err)
	}
	if v, setErr := api.Set(ctx, server.PolicyView{Scope: server.PolicyScope{Fleet: "retail"}, DisabledTools: []string{"x"}, UpdatedBy: "ana"}); setErr != nil || v != 5 ||
		fs.set.Scope.Fleet != "retail" || fs.set.DisabledTools[0] != "x" {
		t.Fatalf("set: %d %v %+v", v, setErr, fs.set)
	}
	fs.clearer = store.ErrNoPolicy
	if _, clearErr := api.Clear(ctx, server.PolicyScope{Fleet: "retail"}, "ana", ""); !errors.Is(clearErr, server.ErrNoPolicy) {
		t.Fatalf("clear missing: %v", clearErr)
	}

	// Default policy, never connected.
	eff, err := api.Effective(ctx, id)
	if err != nil || eff.Source != "default" || eff.Policy != nil || eff.WriteLocked || eff.Capabilities == nil {
		t.Fatalf("default = %+v %v", eff, err)
	}
	// A site policy, and a locked site.
	fs.eff[store.AgentKey(id)] = store.EffectivePolicy{Version: 9, Policy: &store.ToolPolicy{Scope: store.PolicyScope{Fleet: "retail", Site: "lyon"}, AllowReadWrite: true}}
	fs.caps = []string{"mcp", "mcp.write-locked"}
	eff, err = api.Effective(ctx, id)
	if err != nil || eff.Source != "site" || !eff.Policy.AllowReadWrite || !eff.WriteLocked || eff.Version != 9 {
		t.Fatalf("locked site = %+v %v", eff, err)
	}
	api.Changed(ctx, "retail")
}
