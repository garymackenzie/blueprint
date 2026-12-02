// Package relays decides which agent is each site's relay (ADR-0019 §4).
// It is pure: the hub feeds it the site's candidates and stores its
// decisions behind the Store interface (memory with one replica, NATS KV
// across replicas).
//
// Rules: a cluster agent is preferred over a node agent, then the longest
// connected, then by name. A relay that disappears keeps its role for
// Grace (it may be restarting); after that the best candidate takes over.
// A node relay hands the role back to a cluster agent once that has been
// connected for ReturnAfter. Every change gets a new, larger epoch; epochs
// are time based, so they keep increasing across hub restarts.
package relays

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
)

// Defaults.
const (
	DefaultGrace       = 30 * time.Second
	DefaultReturnAfter = 2 * time.Minute
)

// Errors.
var (
	// ErrConflict is returned by Store.CompareAndSet when the stored
	// assignment changed since it was read.
	ErrConflict = errors.New("site relay assignment changed concurrently")
)

// Candidate is an agent that can be its site's relay now.
type Candidate struct {
	Identity  *agentv1.Identity
	Mode      agentv1.AgentMode
	Addresses []string
	// Since is when it became available (its relay tunnel or tunnel connected).
	Since time.Time
}

// Assignment is a site's relay. A zero Relay means none: agents connect
// directly.
type Assignment struct {
	Epoch     uint64            `json:"epoch"`
	Relay     *agentv1.Identity `json:"-"`
	Mode      agentv1.AgentMode `json:"mode"`
	Addresses []string          `json:"addresses,omitempty"`
	Since     time.Time         `json:"since"`
	// LostAt is when the relay was first seen gone; zero while it is up.
	LostAt time.Time `json:"lost_at,omitzero"`
}

// Policy is the timing of decisions.
type Policy struct {
	Grace       time.Duration
	ReturnAfter time.Duration
}

func key(id *agentv1.Identity) string {
	return id.GetFleet() + "/" + id.GetSite() + "/" + id.GetCluster() + "/" + id.GetNode()
}

// Same reports whether a and b name the same agent.
func Same(a, b *agentv1.Identity) bool { return a != nil && b != nil && key(a) == key(b) }

// best picks the preferred candidate: cluster agents first, then the
// longest available, then by identity.
func best(cands []Candidate) *Candidate {
	if len(cands) == 0 {
		return nil
	}
	sorted := slices.Clone(cands)
	slices.SortFunc(sorted, func(a, b Candidate) int {
		ac, bc := a.Mode == agentv1.AgentMode_AGENT_MODE_CLUSTER, b.Mode == agentv1.AgentMode_AGENT_MODE_CLUSTER
		if ac != bc {
			if ac {
				return -1
			}
			return 1
		}
		if c := a.Since.Compare(b.Since); c != 0 {
			return c
		}
		return cmp.Compare(key(a.Identity), key(b.Identity))
	})
	return &sorted[0]
}

// NextEpoch is the epoch after prev at now: larger than prev, and at
// least the time in milliseconds, so it keeps increasing across restarts.
func NextEpoch(prev uint64, now time.Time) uint64 {
	return max(prev+1, uint64(now.UnixMilli()))
}

// Decide returns the site's next assignment and whether it changed. cur is
// the stored one; up says whether its relay is available now (connected
// anywhere); cands are the agents that could take over.
func Decide(cur Assignment, cands []Candidate, up bool, now time.Time, p Policy) (Assignment, bool) {
	if p.Grace <= 0 {
		p.Grace = DefaultGrace
	}
	if p.ReturnAfter <= 0 {
		p.ReturnAfter = DefaultReturnAfter
	}
	top := best(cands)
	assign := func(c *Candidate) (Assignment, bool) {
		return Assignment{Epoch: NextEpoch(cur.Epoch, now), Relay: c.Identity, Mode: c.Mode, Addresses: slices.Clone(c.Addresses), Since: now}, true
	}
	switch {
	case cur.Relay != nil && up:
		if cur.Mode != agentv1.AgentMode_AGENT_MODE_CLUSTER && top != nil &&
			top.Mode == agentv1.AgentMode_AGENT_MODE_CLUSTER && now.Sub(top.Since) >= p.ReturnAfter {
			return assign(top) // the cluster agent is back for good
		}
		next, changed := cur, !cur.LostAt.IsZero()
		next.LostAt = time.Time{}
		for _, c := range cands {
			if Same(c.Identity, cur.Relay) && len(c.Addresses) > 0 && !slices.Equal(c.Addresses, cur.Addresses) {
				next.Addresses, next.Epoch, changed = slices.Clone(c.Addresses), NextEpoch(cur.Epoch, now), true
			}
		}
		return next, changed
	case cur.Relay != nil && cur.LostAt.IsZero():
		next := cur
		next.LostAt = now // start the grace period
		return next, true
	case cur.Relay != nil && now.Sub(cur.LostAt) < p.Grace:
		return cur, false
	case top != nil:
		return assign(top)
	case cur.Relay != nil:
		return Assignment{Epoch: NextEpoch(cur.Epoch, now), Since: now}, true // nobody left: direct
	}
	return cur, false
}

// Store keeps each site's assignment.
type Store interface {
	// Get returns the site's assignment and its revision; a site with none
	// yet returns the zero Assignment and revision 0.
	Get(ctx context.Context, fleet, site string) (Assignment, uint64, error)
	// CompareAndSet stores a if the site's revision is still rev (0: none
	// stored yet), returning the new revision, or ErrConflict.
	CompareAndSet(ctx context.Context, fleet, site string, a Assignment, rev uint64) (uint64, error)
}

// MemoryStore is a Store for a single hub replica.
type MemoryStore struct {
	mu    sync.Mutex
	sites map[string]memEntry
}

type memEntry struct {
	a   Assignment
	rev uint64
}

// Get implements Store.
func (m *MemoryStore) Get(_ context.Context, fleet, site string) (Assignment, uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.sites[fleet+"/"+site]
	return e.a, e.rev, nil
}

// CompareAndSet implements Store.
func (m *MemoryStore) CompareAndSet(_ context.Context, fleet, site string, a Assignment, rev uint64) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sites == nil {
		m.sites = map[string]memEntry{}
	}
	k := fleet + "/" + site
	if m.sites[k].rev != rev {
		return 0, ErrConflict
	}
	m.sites[k] = memEntry{a: a, rev: rev + 1}
	return rev + 1, nil
}
