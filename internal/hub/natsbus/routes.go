package natsbus

import (
	"context"
	"encoding/json"
	"errors"
	"hash/fnv"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// Route expiry (#62). Every entry in the routing bucket expires after the
// route TTL (a bucket setting). The replica holding a tunnel rewrites its
// entry every third of the TTL, so live routes stay and the routes of a
// replica that crashed (no Disconnected, no refresh) are gone within the TTL.
// Agents whose tunnel dropped with it reconnect elsewhere sooner and get a
// new route; the TTL matters for agents that stay away, which would
// otherwise look reachable for ever.

// routeStripes is how many locks the routes of one replica share.
const routeStripes = 64

// lockRoute locks key's route and returns the unlock.
func (b *Bus) lockRoute(key string) func() {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	mu := &b.routeLocks[h.Sum32()%routeStripes]
	mu.Lock()
	return mu.Unlock
}

// refreshEvery is how often RefreshRoutes rewrites routes for ttl: three
// chances before an entry expires.
func refreshEvery(ttl time.Duration) time.Duration { return ttl / 3 }

// refreshGap is the pause between two routes' writes in a pass over n
// routes spread over spread. Pauses under a millisecond are dropped: the
// writes' own round trips pace them.
func refreshGap(n int, spread time.Duration) time.Duration {
	if n < 1 {
		return 0
	}
	gap := spread / time.Duration(n)
	if gap < time.Millisecond {
		return 0
	}
	return gap
}

// RefreshRoutes rewrites this replica's routes every third of the route TTL
// until ctx ends. Each pass is spread over half the interval, so that a
// replica holding many tunnels doesn't write them all at once.
func (b *Bus) RefreshRoutes(ctx context.Context) error {
	every := refreshEvery(b.routeTTL)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			b.refreshPass(ctx, every/2)
		}
	}
}

// localRoute is one of this replica's routes, as a pass sees it.
type localRoute struct {
	key string
	s   *agentSub
}

// refreshPass refreshes every route this replica holds, spread over spread.
// It stops early when NATS is unreachable: the next pass tries again.
func (b *Bus) refreshPass(ctx context.Context, spread time.Duration) {
	b.mu.Lock()
	routes := make([]localRoute, 0, len(b.subs))
	for key, s := range b.subs {
		routes = append(routes, localRoute{key: key, s: s})
	}
	b.mu.Unlock()
	gap := refreshGap(len(routes), spread)
	for i, r := range routes {
		if i > 0 && gap > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(gap):
			}
		}
		if ctx.Err() != nil || !b.nc.IsConnected() {
			return
		}
		b.refresh(ctx, r.key, r.s)
	}
}

// local reports whether s is still key's session on this replica, and one
// whose route it should keep. Callers hold the route's lock.
func (b *Bus) local(key string, s *agentSub) (rev uint64, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.subs[key] != s || s.yielded {
		return 0, false
	}
	return s.rev, true
}

func (b *Bus) setRev(s *agentSub, rev uint64) {
	b.mu.Lock()
	s.rev = rev
	b.mu.Unlock()
}

// refresh rewrites one route, only if the bucket still holds this session's
// entry. If the entry expired (or was never written) while the tunnel
// stayed up, it is created again; if another replica or session holds the
// key, this replica leaves it alone.
func (b *Bus) refresh(ctx context.Context, key string, s *agentSub) {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	defer b.lockRoute(key)()
	rev, ok := b.local(key, s)
	if !ok {
		return // disconnected, or replaced by a newer session
	}
	if rev != 0 {
		if next, err := b.kv.Update(ctx, key, s.route, rev); err == nil {
			b.setRev(s, next)
			return
		}
	}
	// The revision we hold is not the entry's: find out why.
	entry, err := b.kv.Get(ctx, key)
	switch {
	case errors.Is(err, jetstream.ErrKeyNotFound), errors.Is(err, jetstream.ErrKeyDeleted):
		next, cErr := b.kv.Create(ctx, key, s.route)
		if cErr != nil {
			b.log.DebugContext(ctx, "route recreated elsewhere first", "agent", key, "err", cErr)
			return
		}
		b.setRev(s, next)
		b.log.DebugContext(ctx, "recreated an expired agent route", "agent", key)
	case err != nil:
		b.log.DebugContext(ctx, "reading agent route for refresh", "agent", key, "err", err)
	default:
		var r Route
		if json.Unmarshal(entry.Value(), &r) != nil || r.Replica != b.replica || r.Session != s.session {
			b.mu.Lock()
			s.yielded = true // for good: this tunnel is stale and about to be evicted
			b.mu.Unlock()
			b.log.DebugContext(ctx, "agent route held elsewhere: not refreshing it", "agent", key, "replica", r.Replica)
			return
		}
		next, uErr := b.kv.Update(ctx, key, s.route, entry.Revision())
		if uErr != nil {
			b.log.DebugContext(ctx, "refreshing agent route", "agent", key, "err", uErr)
			return
		}
		b.setRev(s, next)
	}
}
