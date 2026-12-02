package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/gateway"
	"github.com/garymackenzie/blueprint/internal/hub/natsbus"
	"github.com/garymackenzie/blueprint/internal/hub/relays"
	"github.com/garymackenzie/blueprint/internal/hub/store"
)

// Site relay assignment (ADR-0019 §4): the hub picks each site's relay
// from the agents that offer to be one, stores the choice with an epoch,
// and tells every agent at the site in a SiteRelay frame, on connect and
// whenever the choice changes.

// relaySweep is how often sites waiting on a decision (a relay in its grace
// period, a cluster agent waiting to take the role back) are looked at.
const relaySweep = 5 * time.Second

// errNotRelay refuses a relay tunnel from a node agent that isn't its
// site's assigned relay.
var errNotRelay = errors.New("node agent is not its site's assigned relay")

// relayRecords stores how agents reach the hub and each site's relay, for
// the UI and API (store.Relays).
type relayRecords interface {
	SetPath(ctx context.Context, id *agentv1.Identity, mode agentv1.AgentMode, path string, via *agentv1.Identity) error
	SetSiteRelay(ctx context.Context, fleet, site string, sr store.SiteRelay) error
}

// relaySender is this replica's gateway, as the assigner needs it.
type relaySender interface {
	Send(ctx context.Context, id *agentv1.Identity, f *agentv1.Frame) error
	SetRelayTrust(ctx context.Context, id *agentv1.Identity, trust agentv1.RelayTrust)
}

// relaySite is what this replica knows about one site's agents.
type relaySite struct {
	agents map[string]gateway.Conn // tunnels, by agent key
	relays map[string]gateway.Conn // relay tunnels, by relay key
}

type relayAssigner struct {
	store   relays.Store
	gw      relaySender
	records relayRecords // nil: not recorded
	// Across replicas (NATS): remoteUp says whether a relay this replica
	// doesn't hold is connected elsewhere (its agent's route), announce
	// tells the other replicas a site's relay changed. Nil with one replica.
	remoteUp func(ctx context.Context, id *agentv1.Identity) bool
	announce func(fleet, site string) error
	// shared is true when the store is shared by every replica; multi when
	// there may be more than one replica (NATS).
	shared, multi bool
	// fleetTrust reads a fleet's relay trust mode (nil: always blind).
	fleetTrust func(ctx context.Context, fleet string) (string, error)
	trustMu    sync.Mutex
	trustCache map[string]cachedTrust
	policy     relays.Policy
	log        *slog.Logger
	now        func() time.Time

	mu      sync.Mutex // serialises decisions, and guards the fields below
	sites   map[string]*relaySite
	pending map[string]struct{} // sites with a decision due later
}

func newRelayAssigner(st relays.Store, gw relaySender, p relays.Policy, log *slog.Logger) *relayAssigner {
	return &relayAssigner{store: st, gw: gw, policy: p, log: log, now: time.Now, sites: map[string]*relaySite{}, pending: map[string]struct{}{}}
}

func siteOf(id *agentv1.Identity) string { return id.GetFleet() + "/" + id.GetSite() }

func (a *relayAssigner) site(id *agentv1.Identity) *relaySite {
	k := siteOf(id)
	s := a.sites[k]
	if s == nil {
		s = &relaySite{agents: map[string]gateway.Conn{}, relays: map[string]gateway.Conn{}}
		a.sites[k] = s
	}
	return s
}

func (a *relayAssigner) forgetIfEmpty(id *agentv1.Identity) {
	k := siteOf(id)
	if s := a.sites[k]; s != nil && len(s.agents) == 0 && len(s.relays) == 0 {
		delete(a.sites, k)
	}
}

// candidates are the agents at s that can be its relay now: cluster agents
// whose relay tunnel is up, and node agents that offer to relay.
func candidates(s *relaySite) []relays.Candidate {
	var out []relays.Candidate
	for k, r := range s.relays {
		if r.Mode != agentv1.AgentMode_AGENT_MODE_CLUSTER {
			continue
		}
		var addrs []string
		if c, ok := s.agents[k]; ok {
			addrs = c.Hello.GetRelayAddresses()
		}
		if len(addrs) > 0 {
			out = append(out, relays.Candidate{Identity: r.Identity, Mode: r.Mode, Addresses: addrs, Since: r.Since})
		}
	}
	for _, c := range s.agents {
		if c.Mode == agentv1.AgentMode_AGENT_MODE_NODE && slices.Contains(c.Hello.GetCapabilities(), "relay") && len(c.Hello.GetRelayAddresses()) > 0 {
			out = append(out, relays.Candidate{Identity: c.Identity, Mode: c.Mode, Addresses: c.Hello.GetRelayAddresses(), Since: c.Since})
		}
	}
	return out
}

// relayUp reports whether the assigned relay is usable from what this
// replica sees: its relay tunnel is up, or, for a node agent that may
// still be opening it, its tunnel is.
func relayUp(s *relaySite, asg relays.Assignment) bool {
	if asg.Relay == nil {
		return false
	}
	k := store.AgentKey(asg.Relay)
	if _, ok := s.relays[k]; ok {
		return true
	}
	_, ok := s.agents[k]
	return ok && asg.Mode == agentv1.AgentMode_AGENT_MODE_NODE
}

// held reports whether this replica holds the relay's relay tunnel or
// tunnel itself, so its own view of the relay decides.
func (a *relayAssigner) held(s *relaySite, asg relays.Assignment) bool {
	k := store.AgentKey(asg.Relay)
	_, relay := s.relays[k]
	_, agent := s.agents[k]
	return relay || agent
}

// reconcile decides the site's assignment again and stores it. Called with
// a.mu held. It returns the assignment in effect and whether it changed.
func (a *relayAssigner) reconcile(ctx context.Context, id *agentv1.Identity) (relays.Assignment, bool, error) {
	s := a.site(id)
	for range 3 {
		cur, rev, err := a.store.Get(ctx, id.GetFleet(), id.GetSite())
		if err != nil {
			return relays.Assignment{}, false, fmt.Errorf("reading site relay: %w", err)
		}
		up := relayUp(s, cur) || (cur.Relay != nil && a.remoteUp != nil && !a.held(s, cur) && a.remoteUp(ctx, cur.Relay))
		next, changed := relays.Decide(cur, candidates(s), up, a.now(), a.policy)
		if next.Relay != nil && !next.LostAt.IsZero() || next.Relay != nil && next.Mode != agentv1.AgentMode_AGENT_MODE_CLUSTER {
			a.pending[siteOf(id)] = struct{}{} // a decision is due later
		} else {
			delete(a.pending, siteOf(id))
		}
		if !changed {
			return cur, false, nil
		}
		if _, err = a.store.CompareAndSet(ctx, id.GetFleet(), id.GetSite(), next, rev); errors.Is(err, relays.ErrConflict) {
			continue
		} else if err != nil {
			return relays.Assignment{}, false, fmt.Errorf("storing site relay: %w", err)
		}
		if next.LostAt.IsZero() || cur.Relay == nil || !relays.Same(cur.Relay, next.Relay) {
			a.log.InfoContext(ctx, "site relay", "fleet", id.GetFleet(), "site", id.GetSite(), "epoch", next.Epoch,
				"relay", identityLabel(next.Relay), "lost", !next.LostAt.IsZero())
		}
		return next, true, nil
	}
	return relays.Assignment{}, false, relays.ErrConflict
}

func identityLabel(id *agentv1.Identity) string {
	if id == nil {
		return "none"
	}
	return store.AgentKey(id)
}

// siteRelayFrame is asg as a SiteRelay frame for agent to.
func siteRelayFrame(asg relays.Assignment, to *agentv1.Identity, trust agentv1.RelayTrust) *agentv1.Frame {
	sr := &agentv1.SiteRelay{Epoch: asg.Epoch, Trust: trust}
	if asg.Relay != nil {
		sr.Relay, sr.Addresses, sr.RelayMode = asg.Relay, slices.Clone(asg.Addresses), asg.Mode
		sr.YouAreRelay = relays.Same(asg.Relay, to)
	}
	return &agentv1.Frame{Body: &agentv1.Frame_SiteRelay{SiteRelay: sr}}
}

// notice is a SiteRelay to send once a.mu is released, and to record if
// the assignment changed.
type notice struct {
	asg         relays.Assignment
	to          []*agentv1.Identity
	changed     bool
	fleet, site string
}

// send delivers n, each send bounded by policyTimeout.
func (a *relayAssigner) send(ctx context.Context, n notice) {
	trust := a.trustFor(ctx, n.asg)
	if n.changed {
		a.applyTrust(ctx, n.fleet, n.site, n.asg, trust)
	}
	if n.changed && a.records != nil {
		rctx, cancel := context.WithTimeout(ctx, policyTimeout)
		sr := store.SiteRelay{Relay: n.asg.Relay, Mode: n.asg.Mode, Trust: trustName(trust), Epoch: n.asg.Epoch, Since: n.asg.Since, LostAt: n.asg.LostAt}
		if err := a.records.SetSiteRelay(rctx, n.fleet, n.site, sr); err != nil {
			a.log.WarnContext(ctx, "recording the site relay", "fleet", n.fleet, "site", n.site, "err", err)
		}
		cancel()
	}
	if n.changed && a.announce != nil {
		if err := a.announce(n.fleet, n.site); err != nil {
			a.log.WarnContext(ctx, "announcing the site relay", "fleet", n.fleet, "site", n.site, "err", err)
		}
	}
	if n.asg.Epoch == 0 {
		return // never assigned: agents connect directly anyway
	}
	for _, id := range n.to {
		sctx, cancel := context.WithTimeout(ctx, policyTimeout)
		if err := a.gw.Send(sctx, id, siteRelayFrame(n.asg, id, trust)); err != nil {
			a.log.DebugContext(ctx, "sending an agent its site relay", "agent", store.AgentKey(id), "err", err)
		}
		cancel()
	}
}

// update decides id's site again. Called with a.mu held. If the
// assignment changed, every agent at the site on this replica is told;
// otherwise only newcomer, if set.
func (a *relayAssigner) update(ctx context.Context, id, newcomer *agentv1.Identity) notice {
	asg, changed, err := a.reconcile(ctx, id)
	defer a.forgetIfEmpty(id)
	if err != nil {
		a.log.WarnContext(ctx, "deciding the site relay", "fleet", id.GetFleet(), "site", id.GetSite(), "err", err)
		return notice{}
	}
	switch {
	case changed:
		n := notice{asg: asg, changed: true, fleet: id.GetFleet(), site: id.GetSite()}
		for _, c := range a.site(id).agents {
			n.to = append(n.to, c.Identity)
		}
		return n
	case newcomer != nil:
		return notice{asg: asg, to: []*agentv1.Identity{newcomer}}
	}
	return notice{}
}

// recordPath stores how the agent reached the hub.
func (a *relayAssigner) recordPath(ctx context.Context, c gateway.Conn) {
	if a.records == nil {
		return
	}
	path := store.PathDirect
	switch {
	case c.Vouched:
		path = store.PathVouched
	case c.Via != nil:
		path = store.PathRelayed
	}
	ctx, cancel := context.WithTimeout(ctx, policyTimeout)
	defer cancel()
	if err := a.records.SetPath(ctx, c.Identity, c.Mode, path, c.Via); err != nil {
		a.log.WarnContext(ctx, "recording how an agent connected", "agent", store.AgentKey(c.Identity), "err", err)
	}
}

// agentConnected records a tunnel and tells the agent its site's relay.
func (a *relayAssigner) agentConnected(ctx context.Context, c gateway.Conn) {
	a.recordPath(ctx, c)
	a.mu.Lock()
	a.site(c.Identity).agents[store.AgentKey(c.Identity)] = c
	n := a.update(ctx, c.Identity, c.Identity)
	a.mu.Unlock()
	a.send(ctx, n)
}

func (a *relayAssigner) agentDisconnected(ctx context.Context, c gateway.Conn) {
	a.mu.Lock()
	s := a.site(c.Identity)
	if cur, ok := s.agents[store.AgentKey(c.Identity)]; ok && cur.SessionID == c.SessionID {
		delete(s.agents, store.AgentKey(c.Identity))
	}
	n := a.update(ctx, c.Identity, nil)
	a.mu.Unlock()
	a.send(ctx, n)
}

// relayChanged is the gateway's OnRelay.
func (a *relayAssigner) relayChanged(ctx context.Context, c gateway.Conn, up bool) {
	a.mu.Lock()
	s := a.site(c.Identity)
	k := store.AgentKey(c.Identity)
	if up {
		s.relays[k] = c
	} else if cur, ok := s.relays[k]; ok && cur.SessionID == c.SessionID {
		delete(s.relays, k)
	}
	n := a.update(ctx, c.Identity, nil)
	a.mu.Unlock()
	a.send(ctx, n)
}

// announced tells this replica's agents at a site about a relay change
// another replica decided.
func (a *relayAssigner) announced(ctx context.Context, fleet, site string) {
	a.mu.Lock()
	s := a.sites[fleet+"/"+site]
	var to []*agentv1.Identity
	if s != nil {
		for _, c := range s.agents {
			to = append(to, c.Identity)
		}
	}
	a.mu.Unlock()
	if s == nil {
		return // nothing of that site here
	}
	asg, _, err := a.store.Get(ctx, fleet, site)
	if err != nil {
		a.log.WarnContext(ctx, "reading an announced site relay", "fleet", fleet, "site", site, "err", err)
		return
	}
	a.applyTrust(ctx, fleet, site, asg, a.trustFor(ctx, asg))
	a.send(ctx, notice{asg: asg, to: to})
}

// allowRelay is the gateway's AllowRelay: cluster agents may always open a
// relay tunnel; a node agent only while it is its site's assigned relay.
func (a *relayAssigner) allowRelay(ctx context.Context, c gateway.Conn) error {
	if c.Mode == agentv1.AgentMode_AGENT_MODE_CLUSTER {
		return nil
	}
	asg, _, err := a.store.Get(ctx, c.Identity.GetFleet(), c.Identity.GetSite())
	if err != nil {
		return fmt.Errorf("reading site relay: %w", err)
	}
	if !relays.Same(asg.Relay, c.Identity) {
		return errNotRelay
	}
	return nil
}

// Run looks at sites with a decision due until ctx ends.
func (a *relayAssigner) Run(ctx context.Context) error {
	t := time.NewTicker(relaySweep)
	defer t.Stop()
	trust := time.NewTicker(trustTTL)
	defer trust.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			a.sweep(ctx)
		case <-trust.C: // picks up trust changes made on other replicas
			a.refreshTrust(ctx, func(string) bool { return true })
		}
	}
}

// sweep decides again for every site with a decision due.
func (a *relayAssigner) sweep(ctx context.Context) {
	var due []notice
	a.mu.Lock()
	for k := range a.pending {
		if s := a.sites[k]; s != nil {
			due = append(due, a.update(ctx, anyIdentity(s), nil))
		} else {
			delete(a.pending, k)
		}
	}
	a.mu.Unlock()
	for _, n := range due {
		a.send(ctx, n)
	}
}

// anyIdentity returns an identity at s, for its fleet and site.
func anyIdentity(s *relaySite) *agentv1.Identity {
	for _, c := range s.agents {
		return c.Identity
	}
	for _, c := range s.relays {
		return c.Identity
	}
	return nil
}

// relayEvents passes tunnel events on and keeps site relays assigned.
type relayEvents struct {
	gateway.Events
	assigner *relayAssigner
}

// Connected implements gateway.Events.
func (e relayEvents) Connected(ctx context.Context, c gateway.Conn) {
	e.Events.Connected(ctx, c)
	e.assigner.agentConnected(ctx, c)
}

// Disconnected implements gateway.Events.
func (e relayEvents) Disconnected(ctx context.Context, c gateway.Conn, reason string) {
	e.Events.Disconnected(ctx, c, reason)
	e.assigner.agentDisconnected(ctx, c)
}

// withRelays makes the gateway keep site relays assigned. It must run
// after the other Events wrappers are in place.
func withRelays(cfg *gateway.Config, p relays.Policy, records relayRecords, log *slog.Logger) *relayAssigner {
	a := newRelayAssigner(&relays.MemoryStore{}, nil, p, log)
	a.records = records
	if cfg.Events == nil {
		cfg.Events = gateway.LogEvents{Logger: log}
	}
	cfg.Events = relayEvents{Events: cfg.Events, assigner: a}
	cfg.OnRelay = a.relayChanged
	cfg.AllowRelay = a.allowRelay
	cfg.RelayTrust = a.trustAtConnect
	return a
}

// shareRelays makes every replica decide site relays from NATS (one
// consistent relay per site, which trusted mode relies on) and tell its
// agents about changes other replicas make.
func shareRelays(ctx context.Context, a *relayAssigner, bus *natsbus.Bus) error {
	sr, err := bus.SiteRelays(ctx)
	if err != nil {
		return err
	}
	a.store, a.announce, a.shared = sr, sr.Announce, true
	a.remoteUp = func(ctx context.Context, id *agentv1.Identity) bool { return bus.Reachable(ctx, id) == nil }
	return sr.OnAnnounce(a.announced)
}

// relaysConsistent reports whether every replica decides site relays from
// one store: a single replica (no NATS), or the shared NATS bucket.
func (t *tunnelServer) relaysConsistent() bool {
	return t.bus == nil || t.assigner.shared
}
