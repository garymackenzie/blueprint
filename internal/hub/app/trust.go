package app

import (
	"context"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/gateway"
	"github.com/garymackenzie/blueprint/internal/hub/relays"
	"github.com/garymackenzie/blueprint/internal/hub/store"
)

// Trusted relays (ADR-0019 §3): a site's relay may vouch for its agents
// only when its fleet is set to trusted, it is a cluster agent, it is the
// site's current relay, and every replica decides relays from one store.

// trustTTL is how long a fleet's trust mode is cached; a change made on
// this replica applies at once, one made on another within this time.
const trustTTL = 30 * time.Second

type cachedTrust struct {
	trust string
	at    time.Time
}

// fleetTrusted reports whether fleet's relays are trusted (cached).
func (a *relayAssigner) fleetTrusted(ctx context.Context, fleet string) bool {
	if a.fleetTrust == nil {
		return false
	}
	a.trustMu.Lock()
	c, ok := a.trustCache[fleet]
	a.trustMu.Unlock()
	if !ok || time.Since(c.at) > trustTTL {
		t, err := a.fleetTrust(ctx, fleet)
		if err != nil {
			a.log.WarnContext(ctx, "reading a fleet's relay trust; treating it as blind", "fleet", fleet, "err", err)
			return false
		}
		c = cachedTrust{trust: t, at: time.Now()}
		a.trustMu.Lock()
		if a.trustCache == nil {
			a.trustCache = map[string]cachedTrust{}
		}
		a.trustCache[fleet] = c
		a.trustMu.Unlock()
	}
	return c.trust == store.TrustTrusted
}

// trustFor is the trust mode in effect for a site with assignment asg.
func (a *relayAssigner) trustFor(ctx context.Context, asg relays.Assignment) agentv1.RelayTrust {
	if asg.Relay == nil || asg.Mode != agentv1.AgentMode_AGENT_MODE_CLUSTER || (a.multi && !a.shared) {
		return agentv1.RelayTrust_RELAY_TRUST_BLIND
	}
	if !a.fleetTrusted(ctx, asg.Relay.GetFleet()) {
		return agentv1.RelayTrust_RELAY_TRUST_BLIND
	}
	return agentv1.RelayTrust_RELAY_TRUST_TRUSTED
}

func trustName(t agentv1.RelayTrust) string {
	if t == agentv1.RelayTrust_RELAY_TRUST_TRUSTED {
		return store.TrustTrusted
	}
	return store.TrustBlind
}

// trustAtConnect is the gateway's RelayTrust: what a relay tunnel is
// granted when it connects. Only the site's current relay may vouch.
func (a *relayAssigner) trustAtConnect(ctx context.Context, c gateway.Conn) agentv1.RelayTrust {
	asg, _, err := a.store.Get(ctx, c.Identity.GetFleet(), c.Identity.GetSite())
	if err != nil || !relays.Same(asg.Relay, c.Identity) || !asg.LostAt.IsZero() {
		return agentv1.RelayTrust_RELAY_TRUST_BLIND
	}
	return a.trustFor(ctx, asg)
}

// applyTrust grants trust to the site's assigned relay if this replica
// holds its relay tunnel, and takes it from any other relay tunnel of the
// site here.
func (a *relayAssigner) applyTrust(ctx context.Context, fleet, site string, asg relays.Assignment, trust agentv1.RelayTrust) {
	if fleet == "" && asg.Relay != nil {
		fleet, site = asg.Relay.GetFleet(), asg.Relay.GetSite()
	}
	a.mu.Lock()
	var held []*agentv1.Identity
	if s := a.sites[fleet+"/"+site]; s != nil {
		for _, r := range s.relays {
			held = append(held, r.Identity)
		}
	}
	a.mu.Unlock()
	for _, id := range held {
		t := agentv1.RelayTrust_RELAY_TRUST_BLIND
		if relays.Same(id, asg.Relay) && asg.LostAt.IsZero() {
			t = trust
		}
		a.gw.SetRelayTrust(ctx, id, t)
	}
}

// trustChanged applies a fleet's new trust mode to its sites on this
// replica (the relay trust API's change hook).
func (a *relayAssigner) trustChanged(ctx context.Context, fleet string) {
	a.trustMu.Lock()
	delete(a.trustCache, fleet)
	a.trustMu.Unlock()
	a.refreshTrust(ctx, func(f string) bool { return f == fleet })
}

// refreshTrust re-applies trust for this replica's sites with relay
// tunnels (those of fleets match accepts), telling their agents when the
// mode in effect changed.
func (a *relayAssigner) refreshTrust(ctx context.Context, match func(fleet string) bool) {
	a.mu.Lock()
	var sites [][2]string
	for _, s := range a.sites {
		if id := anyIdentity(s); id != nil && len(s.relays) > 0 && match(id.GetFleet()) {
			sites = append(sites, [2]string{id.GetFleet(), id.GetSite()})
		}
	}
	a.mu.Unlock()
	for _, fs := range sites {
		a.announced(ctx, fs[0], fs[1])
	}
}
