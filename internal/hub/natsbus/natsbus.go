// Package natsbus connects the agent gateway to NATS (ADR-0004, ADR-0009):
//
//   - connect and disconnect events are published on
//     bp.agent.events.<fleet>.<site>.<cluster>.<node>.{connected,disconnected}
//     ("_" for an empty cluster or node);
//   - the JetStream key-value bucket agent-routes maps each connected agent to
//     the replica and session holding its tunnel;
//   - the holding replica subscribes to bp.agent.to.<identity> and forwards
//     each message (one protobuf Frame) down the tunnel, so any hub component
//     reaches any agent without knowing which replica holds it;
//   - when an agent reconnects to another replica, the old replica sees the
//     connected event and closes its stale tunnel.
package natsbus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/gateway"
)

// Bucket is the agent routing table.
const Bucket = "agent-routes"

// Subject prefixes.
const (
	EventsPrefix = "bp.agent.events"
	ToPrefix     = "bp.agent.to"
)

// Gateway is what the bus needs from the local gateway.
type Gateway interface {
	Send(ctx context.Context, id *agentv1.Identity, f *agentv1.Frame) error
	Evict(id *agentv1.Identity, session string)
}

// Route is a routing-table entry.
type Route struct {
	Replica string    `json:"replica"`
	Session string    `json:"session"`
	Since   time.Time `json:"since"`
}

// Event is published on connect and disconnect.
type Event struct {
	Type     string            `json:"type"` // connected | disconnected
	Identity *agentv1.Identity `json:"-"`
	Fleet    string            `json:"fleet"`
	Site     string            `json:"site"`
	Cluster  string            `json:"cluster,omitempty"`
	Node     string            `json:"node,omitempty"`
	Replica  string            `json:"replica"`
	Session  string            `json:"session"`
	Reason   string            `json:"reason,omitempty"`
	At       time.Time         `json:"at"`
}

// Bus implements gateway.Events over NATS.
type Bus struct {
	nc      *nats.Conn
	kv      jetstream.KeyValue
	replica string
	log     *slog.Logger
	gw      Gateway
	// ctx is for work started by NATS callbacks (forwarding frames); it ends
	// at Close.
	ctx    context.Context
	cancel context.CancelFunc

	mu   sync.Mutex
	subs map[string]agentSub // per connected agent, by token key
	evts *nats.Subscription
}

// agentSub is the frame subscription for one tunnel session.
type agentSub struct {
	session string
	sub     *nats.Subscription
}

var _ gateway.Events = (*Bus)(nil)

// Connect dials NATS and prepares the routing bucket. Call Attach before the
// gateway accepts tunnels, and Close on shutdown.
func Connect(ctx context.Context, url, replica string, log *slog.Logger) (*Bus, error) {
	nc, err := nats.Connect(url, nats.Name("bp-hub "+replica), nats.MaxReconnects(-1), nats.ReconnectWait(time.Second))
	if err != nil {
		return nil, fmt.Errorf("connecting to NATS: %w", err)
	}
	js, err := jetstream.New(nc)
	if err != nil {
		nc.Close()
		return nil, fmt.Errorf("JetStream: %w", err)
	}
	kv, err := js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{
		Bucket: Bucket, Description: "agent -> gateway replica holding its tunnel", History: 1,
	})
	if err != nil {
		nc.Close()
		return nil, fmt.Errorf("creating %s bucket: %w", Bucket, err)
	}
	bctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	return &Bus{nc: nc, kv: kv, replica: replica, log: log, ctx: bctx, cancel: cancel, subs: map[string]agentSub{}}, nil
}

// Attach connects the bus to the local gateway and starts watching connect
// events from other replicas (to evict stale tunnels).
func (b *Bus) Attach(gw Gateway) error {
	b.gw = gw
	sub, err := b.nc.Subscribe(EventsPrefix+".>", func(m *nats.Msg) {
		var ev Event
		if json.Unmarshal(m.Data, &ev) != nil || ev.Type != "connected" || ev.Replica == b.replica {
			return
		}
		id := &agentv1.Identity{Fleet: ev.Fleet, Site: ev.Site, Cluster: ev.Cluster, Node: ev.Node}
		if b.routedHere(id) {
			return // the agent has since come back to us: this event is stale
		}
		b.gw.Evict(id, ev.Session)
	})
	if err != nil {
		return fmt.Errorf("subscribing to agent events: %w", err)
	}
	b.evts = sub
	return nil
}

// routedHere reports whether the routing table says this replica holds id's
// tunnel. NATS doesn't order events from different replicas, but the table
// holds the last writer, so it decides whether a connected event is stale.
// On a lookup error it returns false (evict: the newer tunnel wins).
func (b *Bus) routedHere(id *agentv1.Identity) bool {
	ctx, cancel := context.WithTimeout(b.ctx, sendTimeout)
	defer cancel()
	r, err := b.Lookup(ctx, id)
	return err == nil && r.Replica == b.replica
}

// Close drains subscriptions and the connection.
func (b *Bus) Close() {
	_ = b.nc.Drain()
	b.cancel()
}

// sendTimeout bounds one forwarded frame, so a stuck tunnel can't stall the
// NATS dispatcher.
const sendTimeout = 10 * time.Second

// tokens are the identity as NATS subject tokens ("_" for empty parts;
// identity parts are DNS labels, so they never contain "." or "*").
func tokens(id *agentv1.Identity) string {
	part := func(s string) string {
		if s == "" {
			return "_"
		}
		return s
	}
	return strings.Join([]string{id.GetFleet(), id.GetSite(), part(id.GetCluster()), part(id.GetNode())}, ".")
}

// SubjectTo is where hub components send frames for an agent.
func SubjectTo(id *agentv1.Identity) string { return ToPrefix + "." + tokens(id) }

// Connected implements gateway.Events.
func (b *Bus) Connected(ctx context.Context, c gateway.Conn) {
	key := tokens(c.Identity)
	// Subscribe before advertising the route, so a frame sent as soon as the
	// route appears isn't lost.
	sub, err := b.nc.Subscribe(SubjectTo(c.Identity), func(m *nats.Msg) { b.forward(c.Identity, key, m) }) //nolint:contextcheck // runs long after Connected returns, so it uses the bus context, not the caller's
	if err != nil {
		b.log.WarnContext(ctx, "subscribing for agent frames failed", "agent", key, "err", err)
	} else {
		b.mu.Lock()
		if old, ok := b.subs[key]; ok {
			_ = old.sub.Unsubscribe()
		}
		b.subs[key] = agentSub{session: c.SessionID, sub: sub}
		b.mu.Unlock()
		if err = b.nc.FlushWithContext(ctx); err != nil {
			b.log.WarnContext(ctx, "flushing agent subscription failed", "agent", key, "err", err)
		}
	}
	route, err := json.Marshal(Route{Replica: b.replica, Session: c.SessionID, Since: c.Since})
	if err == nil {
		_, err = b.kv.Put(ctx, key, route)
	}
	if err != nil {
		b.log.WarnContext(ctx, "recording agent route failed", "agent", key, "err", err)
	}
	b.publish(ctx, c, "connected", "")
}

// forward sends one message from NATS down the agent's tunnel.
func (b *Bus) forward(id *agentv1.Identity, key string, m *nats.Msg) {
	ctx, cancel := context.WithTimeout(b.ctx, sendTimeout)
	defer cancel()
	f := &agentv1.Frame{}
	if proto.Unmarshal(m.Data, f) != nil {
		b.log.WarnContext(ctx, "dropping undecodable frame for agent", "agent", key)
		return
	}
	if err := b.gw.Send(ctx, id, f); err != nil && !errors.Is(err, gateway.ErrNotConnected) {
		b.log.WarnContext(ctx, "forwarding frame to agent failed", "agent", key, "err", err)
	}
}

// Disconnected implements gateway.Events.
func (b *Bus) Disconnected(ctx context.Context, c gateway.Conn, reason string) {
	key := tokens(c.Identity)
	b.mu.Lock()
	// Only this session's subscription: a fast reconnect may already have
	// replaced it with the new session's.
	if s, ok := b.subs[key]; ok && s.session == c.SessionID {
		_ = s.sub.Unsubscribe()
		delete(b.subs, key)
	}
	b.mu.Unlock()
	// Remove the route only if it is still ours (the agent may already have
	// reconnected to another replica).
	if entry, err := b.kv.Get(ctx, key); err == nil {
		var r Route
		if json.Unmarshal(entry.Value(), &r) == nil && r.Replica == b.replica && r.Session == c.SessionID {
			if delErr := b.kv.Delete(ctx, key, jetstream.LastRevision(entry.Revision())); delErr != nil {
				b.log.DebugContext(ctx, "route changed before removal", "agent", key, "err", delErr)
			}
		}
	}
	b.publish(ctx, c, "disconnected", reason)
}

func (b *Bus) publish(ctx context.Context, c gateway.Conn, typ, reason string) {
	ev := Event{
		Type: typ, Fleet: c.Identity.GetFleet(), Site: c.Identity.GetSite(), Cluster: c.Identity.GetCluster(),
		Node: c.Identity.GetNode(), Replica: b.replica, Session: c.SessionID, Reason: reason, At: time.Now().UTC(),
	}
	data, err := json.Marshal(ev)
	if err == nil {
		err = b.nc.Publish(EventsPrefix+"."+tokens(c.Identity)+"."+typ, data)
	}
	if err != nil {
		b.log.WarnContext(ctx, "publishing agent event failed", "type", typ, "err", err)
	}
}

// Lookup returns the route for an agent (for tools and tests).
func (b *Bus) Lookup(ctx context.Context, id *agentv1.Identity) (Route, error) {
	entry, err := b.kv.Get(ctx, tokens(id))
	if err != nil {
		return Route{}, err
	}
	var r Route
	return r, json.Unmarshal(entry.Value(), &r)
}
