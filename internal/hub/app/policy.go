package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/gateway"
	"github.com/garymackenzie/blueprint/internal/hub/server"
	"github.com/garymackenzie/blueprint/internal/hub/store"
)

// Tool policy delivery (ADR-0016): the hub sends each agent the policy in
// effect for it when it connects, and again when an admin changes a policy
// for its fleet. Agents keep it in memory only.

// policyStore is what delivery needs (store.ToolPolicies).
type policyStore interface {
	Effective(ctx context.Context, id *agentv1.Identity) (store.EffectivePolicy, error)
	Fleet(ctx context.Context, fleet string) ([]store.ToolPolicy, uint64, error)
	SetCapabilities(ctx context.Context, id *agentv1.Identity, mode agentv1.AgentMode, caps []string) error
}

// policyTunnels is this replica's gateway.
type policyTunnels interface {
	Send(ctx context.Context, id *agentv1.Identity, f *agentv1.Frame) error
	Agents() []gateway.Conn
}

// policyTimeout bounds delivering one agent's policy on connect (recording
// its capabilities included): it runs while the tunnel registers.
const policyTimeout = 3 * time.Second

type policyPusher struct {
	store policyStore
	gw    policyTunnels
	log   *slog.Logger
}

// policyFrame is eff as a ToolPolicy frame.
func policyFrame(eff store.EffectivePolicy) *agentv1.Frame {
	p := &agentv1.ToolPolicy{Version: eff.Version}
	if eff.Policy != nil {
		p.DisabledTools = eff.Policy.DisabledTools
		p.AllowReadWrite = eff.Policy.AllowReadWrite
	}
	return &agentv1.Frame{Body: &agentv1.Frame_ToolPolicy{ToolPolicy: p}}
}

// send sends the agent eff.
func (p *policyPusher) send(ctx context.Context, id *agentv1.Identity, eff store.EffectivePolicy) {
	if err := p.gw.Send(ctx, id, policyFrame(eff)); err != nil {
		p.log.DebugContext(ctx, "sending an agent its tool policy", "agent", store.AgentKey(id), "err", err)
	}
}

// connected records the agent's capabilities and sends its policy, within
// policyTimeout altogether.
func (p *policyPusher) connected(ctx context.Context, c gateway.Conn) {
	ctx, cancel := context.WithTimeout(ctx, policyTimeout)
	defer cancel()
	if err := p.store.SetCapabilities(ctx, c.Identity, c.Mode, c.Hello.GetCapabilities()); err != nil {
		p.log.WarnContext(ctx, "recording agent capabilities", "agent", store.AgentKey(c.Identity), "err", err)
	}
	eff, err := p.store.Effective(ctx, c.Identity)
	if err != nil {
		// The agent keeps the policy it has (or the read-only default).
		p.log.WarnContext(ctx, "reading an agent's tool policy", "agent", store.AgentKey(c.Identity), "err", err)
		return
	}
	p.send(ctx, c.Identity, eff)
}

// pushFleet sends every agent of fleet that this replica holds its policy,
// reading the fleet's policies once.
func (p *policyPusher) pushFleet(ctx context.Context, fleet string) {
	var mine []gateway.Conn
	for _, c := range p.gw.Agents() {
		if c.Identity.GetFleet() == fleet {
			mine = append(mine, c)
		}
	}
	if len(mine) == 0 {
		return
	}
	rctx, cancel := context.WithTimeout(ctx, policyTimeout)
	ps, version, err := p.store.Fleet(rctx, fleet)
	cancel()
	if err != nil {
		p.log.WarnContext(ctx, "reading a fleet's tool policies", "fleet", fleet, "err", err)
		return
	}
	for _, c := range mine {
		sctx, cancel := context.WithTimeout(ctx, policyTimeout)
		p.send(sctx, c.Identity, store.EffectivePolicy{Policy: store.ResolvePolicy(ps, c.Identity), Version: version})
		cancel()
	}
}

// policyEvents passes tunnel events on, and sends each newly connected
// agent its tool policy.
type policyEvents struct {
	gateway.Events
	pusher *policyPusher
}

// Connected implements gateway.Events.
func (e policyEvents) Connected(ctx context.Context, c gateway.Conn) {
	e.Events.Connected(ctx, c)
	e.pusher.connected(ctx, c)
}

// policyChanges announces policy changes: to every replica through NATS,
// or straight to this replica's agents without it.
type policyChanges struct {
	publish func(fleet string) error // nil without NATS
	pusher  *policyPusher
	log     *slog.Logger
}

// Changed is called after a policy for fleet (or one of its sites or
// agents) changed.
func (c policyChanges) Changed(ctx context.Context, fleet string) {
	if c.publish == nil {
		c.pusher.pushFleet(ctx, fleet)
		return
	}
	if err := c.publish(fleet); err != nil {
		// Agents get the new policy when they next connect.
		c.log.WarnContext(ctx, "announcing a tool policy change", "fleet", fleet, "err", err)
	}
}

// withPolicies makes the gateway send each connecting agent its tool policy
// (and record its capabilities). The caller sets the pusher's gateway once
// it exists.
func withPolicies(gcfg *gateway.Config, pool *pgxpool.Pool, log *slog.Logger) *policyPusher {
	pusher := &policyPusher{store: &store.ToolPolicies{Pool: pool}, log: log}
	events := gcfg.Events
	if events == nil {
		events = gateway.LogEvents{Logger: log}
	}
	gcfg.Events = policyEvents{Events: events, pusher: pusher}
	return pusher
}

// policyAPIStore is what the tool-policy API needs (store.ToolPolicies).
type policyAPIStore interface {
	List(ctx context.Context, fleets []string, fleet string) ([]store.ToolPolicy, error)
	Set(ctx context.Context, p store.ToolPolicy) (uint64, error)
	Clear(ctx context.Context, sc store.PolicyScope, by, tokenID string) (uint64, error)
	Effective(ctx context.Context, id *agentv1.Identity) (store.EffectivePolicy, error)
	Capabilities(ctx context.Context, id *agentv1.Identity) ([]string, error)
}

// policyAPI serves the tool-policy API (server.PolicyStore).
type policyAPI struct {
	store   policyAPIStore
	changes policyChanges
}

func scopeView(sc store.PolicyScope) server.PolicyScope {
	return server.PolicyScope{Fleet: sc.Fleet, Site: sc.Site, Cluster: sc.Cluster, Node: sc.Node, Level: sc.Level()}
}

func policyView(p store.ToolPolicy) server.PolicyView {
	disabled := p.DisabledTools
	if disabled == nil {
		disabled = []string{}
	}
	return server.PolicyView{Scope: scopeView(p.Scope), DisabledTools: disabled, AllowReadWrite: p.AllowReadWrite, UpdatedBy: p.UpdatedBy, UpdatedAt: p.UpdatedAt}
}

func storeScope(sc server.PolicyScope) store.PolicyScope {
	return store.PolicyScope{Fleet: sc.Fleet, Site: sc.Site, Cluster: sc.Cluster, Node: sc.Node}
}

// List implements server.PolicyStore.
func (a policyAPI) List(ctx context.Context, fleets []string, fleet string) ([]server.PolicyView, error) {
	ps, err := a.store.List(ctx, fleets, fleet)
	if err != nil {
		return nil, err
	}
	out := make([]server.PolicyView, 0, len(ps))
	for _, p := range ps {
		out = append(out, policyView(p))
	}
	return out, nil
}

// Set implements server.PolicyStore.
func (a policyAPI) Set(ctx context.Context, p server.PolicyView) (uint64, error) {
	return a.store.Set(ctx, store.ToolPolicy{
		Scope: storeScope(p.Scope), DisabledTools: p.DisabledTools, AllowReadWrite: p.AllowReadWrite, UpdatedBy: p.UpdatedBy, TokenID: p.TokenID,
	})
}

// Clear implements server.PolicyStore.
func (a policyAPI) Clear(ctx context.Context, sc server.PolicyScope, by, tokenID string) (uint64, error) {
	v, err := a.store.Clear(ctx, storeScope(sc), by, tokenID)
	if errors.Is(err, store.ErrNoPolicy) {
		return 0, fmt.Errorf("%w: %w", server.ErrNoPolicy, err)
	}
	return v, err
}

// Effective implements server.PolicyStore.
func (a policyAPI) Effective(ctx context.Context, id *agentv1.Identity) (server.EffectivePolicyView, error) {
	eff, err := a.store.Effective(ctx, id)
	if err != nil {
		return server.EffectivePolicyView{}, err
	}
	caps, err := a.store.Capabilities(ctx, id)
	if err != nil {
		return server.EffectivePolicyView{}, err
	}
	if caps == nil {
		caps = []string{}
	}
	out := server.EffectivePolicyView{Source: "default", Version: eff.Version, Capabilities: caps, WriteLocked: slices.Contains(caps, "mcp.write-locked")}
	if eff.Policy != nil {
		v := policyView(*eff.Policy)
		out.Policy, out.Source = &v, eff.Policy.Scope.Level()
	}
	return out, nil
}

// Changed implements server.PolicyStore.
func (a policyAPI) Changed(ctx context.Context, fleet string) { a.changes.Changed(ctx, fleet) }
