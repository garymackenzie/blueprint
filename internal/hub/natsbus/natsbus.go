// Package natsbus connects the agent gateway to NATS (ADR-0004, ADR-0009):
//
//   - connect and disconnect events are published on
//     bp.agent.events.<fleet>.<site>.<cluster>.<node>.{connected,disconnected}
//     ("_" for an empty cluster or node);
//   - the JetStream key-value bucket agent-routes maps each connected agent to
//     the replica and session holding its tunnel. Entries expire after the
//     route TTL unless the holding replica refreshes them (RefreshRoutes), so
//     a replica that crashes leaves no routes behind for long;
//   - the holding replica subscribes to bp.agent.to.<identity> and forwards
//     each message (one protobuf Frame) down the tunnel, so any hub component
//     reaches any agent without knowing which replica holds it;
//   - when an agent reconnects to another replica, the old replica sees the
//     connected event and closes its stale tunnel. Both replicas can be
//     subscribed to the agent's subject for a moment, but a frame still
//     reaches the agent once: the agent closes its old tunnel before it
//     dials again, and the new replica subscribes only once the new tunnel
//     is up, so the stale replica's copy goes to a closed tunnel (ADR-0018).
package natsbus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/agentmcp"
	"github.com/garymackenzie/blueprint/internal/hub/gateway"
	"github.com/garymackenzie/blueprint/internal/hub/ingest"
	"github.com/garymackenzie/blueprint/internal/protocol/mcptunnel"
)

// Bucket is the agent routing table.
const Bucket = "agent-routes"

// Subject prefixes.
const (
	EventsPrefix = "bp.agent.events"
	ToPrefix     = "bp.agent.to"
	// MCPPrefix is where the replica holding an agent's tunnel publishes the
	// agent's MCP messages: bp.mcp.reply.<stream_id> (ADR-0016).
	MCPPrefix = "bp.mcp.reply"
	// PolicySubject announces a tool-policy change; the message is the fleet
	// whose agents should get their policy again (ADR-0016).
	PolicySubject = "bp.policy.changed"
	// DesiredPrefix announces a fleet's new desired-state head:
	// bp.desired.head.<fleet>, the message a JSON desiredstore.HeadChanged
	// (ADR-0023).
	DesiredPrefix = "bp.desired.head"
	// agentHeader carries the agent's identity (as subject tokens), verified
	// by the gateway holding its tunnel.
	agentHeader = "Bp-Agent"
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
	nc *nats.Conn
	js jetstream.JetStream
	// Names, namespaced if a Namespace was given: the routing bucket, the
	// event and to-agent subject prefixes, the state stream and its subjects.
	bucket, eventsPrefix, toPrefix, stateStream, statePrefix, mcpPrefix, policySubject, desiredPrefix string
	kv                                                                                                jetstream.KeyValue
	replica                                                                                           string
	namespace                                                                                         string // "" for the default names
	routeTTL                                                                                          time.Duration
	log                                                                                               *slog.Logger
	gw                                                                                                Gateway
	// ctx is for work started by NATS callbacks (forwarding frames); it ends
	// at Close.
	ctx    context.Context
	cancel context.CancelFunc

	mu   sync.Mutex
	subs map[string]*agentSub // per connected agent, by token key
	evts *nats.Subscription
	// routeLocks serialise writes to one agent's route (connect, refresh,
	// disconnect), so a refresh never brings back a route just removed.
	// Striped by key: agents don't wait for each other's writes.
	routeLocks [routeStripes]sync.Mutex
}

// agentSub is the frame subscription and route of one tunnel session.
type agentSub struct {
	session string
	sub     *nats.Subscription
	route   []byte // the route entry as written
	rev     uint64 // its revision in the bucket (0: unknown)
	// yielded is set once another replica or session holds the route: this
	// one never writes it again.
	yielded bool
}

var _ gateway.Events = (*Bus)(nil)

// Connect dials NATS and prepares the routing bucket. Call Attach before the
// gateway accepts tunnels, and Close on shutdown.
func Connect(ctx context.Context, url, replica string, log *slog.Logger, opts ...Option) (*Bus, error) {
	cfg := options{}
	for _, o := range opts {
		o(&cfg)
	}
	if cfg.namespace != "" && !namespaceRE.MatchString(cfg.namespace) {
		return nil, fmt.Errorf("NATS namespace %q: use lower-case letters, digits and '-'", cfg.namespace)
	}
	if cfg.routeTTL <= 0 {
		cfg.routeTTL = DefaultRouteTTL
	}
	auth, err := cfg.auth.natsOptions()
	if err != nil {
		return nil, err
	}
	nc, err := nats.Connect(url, append([]nats.Option{nats.Name("bp-hub " + replica), nats.MaxReconnects(-1), nats.ReconnectWait(time.Second)}, auth...)...)
	if err != nil {
		return nil, fmt.Errorf("connecting to NATS: %w", err)
	}
	js, err := jetstream.New(nc)
	if err != nil {
		nc.Close()
		return nil, fmt.Errorf("JetStream: %w", err)
	}
	b := &Bus{
		nc: nc, js: js, replica: replica, namespace: cfg.namespace, routeTTL: cfg.routeTTL, log: log, subs: map[string]*agentSub{},
		bucket: Bucket, eventsPrefix: EventsPrefix, toPrefix: ToPrefix, stateStream: StateStream, statePrefix: StatePrefix,
		mcpPrefix: MCPPrefix, policySubject: PolicySubject, desiredPrefix: DesiredPrefix,
	}
	if ns := cfg.namespace; ns != "" {
		// Every name moves under bp.ns.<ns>, outside the default names.
		b.bucket, b.stateStream = Bucket+"-"+ns, StateStream+"-"+ns
		b.eventsPrefix, b.toPrefix, b.statePrefix = "bp.ns."+ns+".agent.events", "bp.ns."+ns+".agent.to", "bp.ns."+ns+".state"
		b.mcpPrefix = "bp.ns." + ns + ".mcp.reply"
		b.policySubject = "bp.ns." + ns + ".policy.changed"
		b.desiredPrefix = "bp.ns." + ns + ".desired.head"
	}
	if b.kv, err = js.CreateOrUpdateKeyValue(ctx, jetstream.KeyValueConfig{
		Bucket: b.bucket, Description: "agent -> gateway replica holding its tunnel", History: 1,
		TTL: b.routeTTL,
	}); err != nil {
		nc.Close()
		return nil, fmt.Errorf("creating %s bucket: %w", b.bucket, err)
	}
	b.ctx, b.cancel = context.WithCancel(context.WithoutCancel(ctx))
	return b, nil
}

// Attach connects the bus to the local gateway and starts watching connect
// events from other replicas (to evict stale tunnels).
func (b *Bus) Attach(gw Gateway) error {
	b.gw = gw
	sub, err := b.nc.Subscribe(b.eventsPrefix+".>", func(m *nats.Msg) {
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

// SubjectTo is where hub components send frames for an agent (default
// namespace).
func SubjectTo(id *agentv1.Identity) string { return ToPrefix + "." + tokens(id) }

// SubjectTo is where frames for an agent go on this bus (its namespace).
func (b *Bus) SubjectTo(id *agentv1.Identity) string { return b.toPrefix + "." + tokens(id) }

// EventSubject is where this bus publishes an agent's events of a type.
func (b *Bus) EventSubject(id *agentv1.Identity, typ string) string {
	return b.eventsPrefix + "." + tokens(id) + "." + typ
}

// Connected implements gateway.Events.
func (b *Bus) Connected(ctx context.Context, c gateway.Conn) {
	key := tokens(c.Identity)
	route, err := json.Marshal(Route{Replica: b.replica, Session: c.SessionID, Since: c.Since})
	if err != nil {
		b.log.WarnContext(ctx, "encoding agent route failed", "agent", key, "err", err)
		return
	}
	s := &agentSub{session: c.SessionID, route: route}
	// Subscribe before advertising the route, so a frame sent as soon as the
	// route appears isn't lost.
	sub, err := b.nc.Subscribe(b.SubjectTo(c.Identity), func(m *nats.Msg) { b.forward(c.Identity, key, m) }) //nolint:contextcheck // runs long after Connected returns, so it uses the bus context, not the caller's
	if err != nil {
		b.log.WarnContext(ctx, "subscribing for agent frames failed", "agent", key, "err", err)
	}
	s.sub = sub
	b.mu.Lock()
	if old, ok := b.subs[key]; ok && old.sub != nil {
		_ = old.sub.Unsubscribe()
	}
	b.subs[key] = s
	b.mu.Unlock()
	if sub != nil {
		if err = b.nc.FlushWithContext(ctx); err != nil {
			b.log.WarnContext(ctx, "flushing agent subscription failed", "agent", key, "err", err)
		}
	}
	unlock := b.lockRoute(key)
	rev, err := b.kv.Put(ctx, key, route)
	if err == nil {
		b.mu.Lock()
		s.rev = rev
		b.mu.Unlock()
	}
	unlock()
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
		if s.sub != nil {
			_ = s.sub.Unsubscribe()
		}
		delete(b.subs, key)
	}
	b.mu.Unlock()
	b.removeRoute(ctx, key, c.SessionID)
	b.publish(ctx, c, "disconnected", reason)
}

// removeRoute deletes key's route if it is still this replica's session
// (the agent may already have reconnected to another replica). Holding the
// route's lock, a refresh that started before the session left b.subs ends
// first, and none starts after.
func (b *Bus) removeRoute(ctx context.Context, key, session string) {
	defer b.lockRoute(key)()
	entry, err := b.kv.Get(ctx, key)
	if err != nil {
		return
	}
	var r Route
	if json.Unmarshal(entry.Value(), &r) == nil && r.Replica == b.replica && r.Session == session {
		if delErr := b.kv.Delete(ctx, key, jetstream.LastRevision(entry.Revision())); delErr != nil {
			b.log.DebugContext(ctx, "route changed before removal", "agent", key, "err", delErr)
		}
	}
}

func (b *Bus) publish(ctx context.Context, c gateway.Conn, typ, reason string) {
	ev := Event{
		Type: typ, Fleet: c.Identity.GetFleet(), Site: c.Identity.GetSite(), Cluster: c.Identity.GetCluster(),
		Node: c.Identity.GetNode(), Replica: b.replica, Session: c.SessionID, Reason: reason, At: time.Now().UTC(),
	}
	data, err := json.Marshal(ev)
	if err == nil {
		err = b.nc.Publish(b.EventSubject(c.Identity, typ), data)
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

// Option configures Connect.
type Option func(*options)

type options struct {
	namespace string
	routeTTL  time.Duration
	auth      AuthConfig
}

// DefaultRouteTTL is how long a route outlives its last refresh when no
// RouteTTL is given: three times the default tunnel re-validation interval.
const DefaultRouteTTL = 15 * time.Minute

// RouteTTL sets how long a route entry lasts unless the replica holding the
// tunnel refreshes it; RefreshRoutes refreshes every third of it. The TTL
// is a setting of the whole bucket, so every replica should use the same.
func RouteTTL(d time.Duration) Option { return func(o *options) { o.routeTTL = d } }

var namespaceRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,30}[a-z0-9])?$`)

// Namespace keeps this hub apart from other hubs (or test runs) sharing the
// NATS server: every subject moves under bp.ns.<ns> (events, to-agent,
// state), and the bucket and stream get a -<ns> suffix. Empty uses the
// default names.
func Namespace(ns string) Option { return func(o *options) { o.namespace = ns } }

// Agent state stream (#26, ADR-0010).
const (
	// StateStream holds agents' state frames until an ingest worker applies them.
	StateStream = "AGENT_STATE"
	// StatePrefix is the subject prefix: bp.state.<fleet>.<site>.<cluster|_>.<node|_>.
	StatePrefix    = "bp.state"
	ingestConsumer = "ingest"
	modeHeader     = "Bp-Mode"
	publishTimeout = 10 * time.Second
	maxPerAgent    = 512
	handleTimeout  = 30 * time.Second
)

// ErrNotConnected means the hub has no NATS connection right now.
var ErrNotConnected = errors.New("not connected to NATS")

// MaxPayload is the largest message NATS accepts (the server's max_payload).
func (b *Bus) MaxPayload() int64 { return b.nc.MaxPayload() }

// StateHandler applies one state frame; attempt counts deliveries from 1.
type StateHandler func(ctx context.Context, id *agentv1.Identity, mode agentv1.AgentMode, f *agentv1.Frame, attempt int) ingest.Outcome

// PublishState puts a state frame (heartbeat, snapshot chunk, delta) on the
// AGENT_STATE stream. It waits for JetStream's acknowledgement, so a full or
// unavailable stream pushes back on the agent's read loop instead of
// silently dropping state.
func (b *Bus) PublishState(ctx context.Context, c gateway.Conn, f *agentv1.Frame) error {
	if !b.nc.IsConnected() {
		return ErrNotConnected // fail fast during a NATS outage
	}
	data, err := proto.Marshal(f)
	if err != nil {
		return fmt.Errorf("encoding state frame: %w", err)
	}
	pctx, cancel := context.WithTimeout(ctx, publishTimeout)
	defer cancel()
	msg := &nats.Msg{Subject: b.statePrefix + "." + tokens(c.Identity), Data: data, Header: nats.Header{}}
	msg.Header.Set(modeHeader, c.Mode.String())
	// While this agent's subject is full (ingest hasn't caught up with it),
	// wait and retry: the tunnel's frame queue then fills and the gateway
	// slows the agent down, instead of losing frames.
	wait := 50 * time.Millisecond
	for {
		if _, err = b.js.PublishMsg(pctx, msg); err == nil {
			return nil
		}
		if !subjectFull(err) {
			return fmt.Errorf("publishing agent state: %w", err)
		}
		select {
		case <-pctx.Done():
			return fmt.Errorf("publishing agent state: the agent's stream subject stayed full: %w", err)
		case <-time.After(wait):
			wait = min(2*wait, time.Second)
		}
	}
}

// errCodeStreamStoreFailed is nats-server's JSStreamStoreFailedF (not
// exported by nats.go).
const errCodeStreamStoreFailed jetstream.ErrorCode = 10077

// subjectFull reports whether a publish was refused because the subject
// reached MaxMsgsPerSubject. The server reports it as the generic store
// failure (err_code 10077), so the description tells it apart.
func subjectFull(err error) bool {
	var api *jetstream.APIError
	return errors.As(err, &api) && api.ErrorCode == errCodeStreamStoreFailed &&
		strings.Contains(api.Description, "maximum messages per subject")
}

// ensureState creates or updates the stream and the shared ingest consumer.
func (b *Bus) ensureState(ctx context.Context) (jetstream.Consumer, error) {
	if _, err := b.js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name: b.stateStream, Description: "agent state frames waiting for ingest (ADR-0010)",
		Subjects: []string{b.statePrefix + ".>"}, Retention: jetstream.WorkQueuePolicy,
		Storage: jetstream.FileStorage, MaxAge: 24 * time.Hour, MaxBytes: 1 << 30, Discard: jetstream.DiscardNew,
		// Per agent: a full subject refuses only that agent's frames, so one
		// agent can't fill the stream for everyone.
		MaxMsgsPerSubject: maxPerAgent, DiscardNewPerSubject: true,
	}); err != nil {
		return nil, fmt.Errorf("creating %s stream: %w", b.stateStream, err)
	}
	cons, err := b.js.CreateOrUpdateConsumer(ctx, b.stateStream, jetstream.ConsumerConfig{
		Durable: ingestConsumer, Description: "hub ingest workers (every replica)",
		AckPolicy: jetstream.AckExplicitPolicy, AckWait: handleTimeout + 5*time.Second, MaxAckPending: 4096,
	})
	if err != nil {
		return nil, fmt.Errorf("creating ingest consumer: %w", err)
	}
	return cons, nil
}

// ConsumeState runs workers that apply state frames from the stream until
// ctx ends. Every replica runs them on the same durable consumer, so each
// frame is handled once; per-agent ordering is the store's job (ADR-0010).
func (b *Bus) ConsumeState(ctx context.Context, workers int, h StateHandler) error {
	cons, err := b.ensureState(ctx)
	if err != nil {
		return err
	}
	if workers < 1 {
		workers = 1
	}
	var started []jetstream.ConsumeContext
	defer func() {
		for _, cc := range started {
			cc.Stop()
		}
	}()
	for range workers {
		// One message per worker at a time: AckWait then measures handling,
		// not time queued in a client buffer, and replicas share the work.
		cc, cErr := cons.Consume(func(m jetstream.Msg) { b.handleState(ctx, m, h) }, jetstream.PullMaxMessages(1))
		if cErr != nil {
			return fmt.Errorf("starting ingest worker: %w", cErr)
		}
		started = append(started, cc)
	}
	<-ctx.Done()
	return nil
}

// handleState decodes one message, applies it and acknowledges accordingly.
// An in-flight frame interrupted by shutdown is redelivered to another worker.
func (b *Bus) handleState(ctx context.Context, m jetstream.Msg, h StateHandler) {
	ctx, cancel := context.WithTimeout(ctx, handleTimeout)
	defer cancel()
	id, ok := identityFromSubject(b.statePrefix, m.Subject())
	f := &agentv1.Frame{}
	if !ok || proto.Unmarshal(m.Data(), f) != nil {
		b.log.WarnContext(ctx, "discarding malformed agent state message", "subject", m.Subject())
		_ = m.Term()
		return
	}
	_ = m.InProgress() // restart AckWait now that handling starts
	mode := agentv1.AgentMode(agentv1.AgentMode_value[m.Headers().Get(modeHeader)])
	attempt := 1
	if meta, mErr := m.Metadata(); mErr == nil {
		attempt = int(meta.NumDelivered) //nolint:gosec // delivery counts are small
	}
	switch h(ctx, id, mode, f, attempt) {
	case ingest.Retry:
		_ = m.NakWithDelay(retryDelay(attempt))
	case ingest.Drop:
		_ = m.Term()
	default:
		_ = m.Ack()
	}
}

// retryDelay backs off redeliveries: 1s, 2s, 4s ... up to 30s.
func retryDelay(attempt int) time.Duration {
	d := time.Second
	for i := 1; i < attempt && d < 30*time.Second; i++ {
		d *= 2
	}
	return min(d, 30*time.Second)
}

// identityFromSubject parses <prefix>.<fleet>.<site>.<cluster|_>.<node|_>.
func identityFromSubject(prefix, subject string) (*agentv1.Identity, bool) {
	rest, found := strings.CutPrefix(subject, prefix+".")
	parts := strings.Split(rest, ".")
	if !found || len(parts) != 4 {
		return nil, false
	}
	un := func(s string) string {
		if s == "_" {
			return ""
		}
		return s
	}
	return &agentv1.Identity{Fleet: parts[0], Site: parts[1], Cluster: un(parts[2]), Node: un(parts[3])}, true
}

// StateLag is how many state frames wait for ingest (pending plus being
// handled), for the lag metric.
func (b *Bus) StateLag(ctx context.Context) (uint64, error) {
	cons, err := b.js.Consumer(ctx, b.stateStream, ingestConsumer)
	if err != nil {
		return 0, fmt.Errorf("ingest consumer: %w", err)
	}
	info, err := cons.Info(ctx)
	if err != nil {
		return 0, fmt.Errorf("ingest consumer info: %w", err)
	}
	return info.NumPending + uint64(info.NumAckPending), nil //nolint:gosec // non-negative count
}

// SendTo delivers a frame to an agent through whichever replica holds its
// tunnel (bp.agent.to.<identity>). Delivery is best effort.
func (b *Bus) SendTo(id *agentv1.Identity, f *agentv1.Frame) error {
	data, err := proto.Marshal(f)
	if err != nil {
		return fmt.Errorf("encoding frame: %w", err)
	}
	if err = b.nc.Publish(b.SubjectTo(id), data); err != nil {
		return fmt.Errorf("sending frame to agent: %w", err)
	}
	return nil
}

// MCP between replicas (ADR-0016). A session is opened from whichever
// replica a request arrived on: its messages reach the agent through
// SendMCP (bp.agent.to.<identity>, like any frame), and the replica holding
// the tunnel publishes the agent's replies with PublishMCP on
// bp.mcp.reply.<stream_id>, stamped with the agent's verified identity.

// Reachable implements agentmcp.Router: agentmcp.ErrAgentOffline if no
// replica holds id's tunnel.
func (b *Bus) Reachable(ctx context.Context, id *agentv1.Identity) error {
	_, err := b.Lookup(ctx, id)
	if errors.Is(err, jetstream.ErrKeyNotFound) {
		return agentmcp.ErrAgentOffline
	}
	if err != nil {
		return fmt.Errorf("looking up the agent's route: %w", err)
	}
	return nil
}

// SendMCP delivers an MCP message to an agent, through whichever replica
// holds its tunnel.
func (b *Bus) SendMCP(_ context.Context, id *agentv1.Identity, m *agentv1.McpMessage) error {
	return b.SendTo(id, &agentv1.Frame{Body: &agentv1.Frame_Mcp{Mcp: m}})
}

// PublishMCP publishes an MCP message from an agent whose tunnel this
// replica holds (id is the tunnel's verified identity).
func (b *Bus) PublishMCP(_ context.Context, id *agentv1.Identity, m *agentv1.McpMessage) error {
	if !mcptunnel.ValidStreamID(m.GetStreamId()) {
		return fmt.Errorf("invalid mcp stream id %q", m.GetStreamId())
	}
	data, err := proto.Marshal(m)
	if err != nil {
		return fmt.Errorf("encoding mcp message: %w", err)
	}
	msg := &nats.Msg{Subject: b.mcpPrefix + "." + m.GetStreamId(), Data: data, Header: nats.Header{}}
	msg.Header.Set(agentHeader, tokens(id))
	if err = b.nc.PublishMsg(msg); err != nil {
		return fmt.Errorf("publishing mcp message: %w", err)
	}
	return nil
}

var _ agentmcp.Router = (*Bus)(nil)

// ListenMCP passes the agent messages for stream to fn, with the identity
// the holding replica verified, until stop is called.
func (b *Bus) ListenMCP(stream string, fn func(*agentv1.Identity, *agentv1.McpMessage)) (func(), error) {
	if !mcptunnel.ValidStreamID(stream) {
		return nil, fmt.Errorf("invalid mcp stream id %q", stream)
	}
	sub, err := b.nc.Subscribe(b.mcpPrefix+"."+stream, func(msg *nats.Msg) {
		id, ok := identityFromSubject("x", "x."+msg.Header.Get(agentHeader))
		m := &agentv1.McpMessage{}
		if !ok || proto.Unmarshal(msg.Data, m) != nil || m.GetStreamId() != stream {
			b.log.Warn("dropping a malformed mcp message", "stream", stream)
			return
		}
		fn(id, m)
	})
	if err != nil {
		return nil, fmt.Errorf("subscribing to mcp replies: %w", err)
	}
	// Make sure the server has the subscription before the first request
	// goes out, so the reply isn't missed.
	if err = b.nc.Flush(); err != nil {
		_ = sub.Unsubscribe()
		return nil, fmt.Errorf("flushing mcp subscription: %w", err)
	}
	return func() {
		if err := sub.Unsubscribe(); err != nil {
			b.log.Debug("unsubscribing from mcp replies", "stream", stream, "err", err)
		}
	}, nil
}

// PublishPolicyChanged tells every replica that fleet's tool policies
// changed, so each pushes them to the agents it holds.
func (b *Bus) PublishPolicyChanged(fleet string) error {
	if err := b.nc.Publish(b.policySubject, []byte(fleet)); err != nil {
		return fmt.Errorf("announcing tool policy change: %w", err)
	}
	return nil
}

// OnPolicyChanged calls fn with the fleet of each tool-policy change, on any
// replica, until the bus closes. fn runs on NATS's dispatcher: it should
// return quickly.
func (b *Bus) OnPolicyChanged(fn func(ctx context.Context, fleet string)) error {
	if _, err := b.nc.Subscribe(b.policySubject, func(m *nats.Msg) { fn(b.ctx, string(m.Data)) }); err != nil {
		return fmt.Errorf("subscribing to tool policy changes: %w", err)
	}
	return nil
}

// PublishDesiredHead announces a fleet's new desired-state head to every
// replica. The fleet is a DNS label, so it is one subject token.
func (b *Bus) PublishDesiredHead(fleet string, payload []byte) error {
	if err := b.nc.Publish(b.desiredPrefix+"."+fleet, payload); err != nil {
		return fmt.Errorf("announcing desired-state head: %w", err)
	}
	return nil
}

// OnDesiredHead calls fn with each fleet's head-change message, on any
// replica, until the bus closes. fn runs on NATS's dispatcher: it should
// return quickly.
func (b *Bus) OnDesiredHead(fn func(ctx context.Context, fleet string, payload []byte)) error {
	prefix := b.desiredPrefix + "."
	if _, err := b.nc.Subscribe(prefix+"*", func(m *nats.Msg) {
		fn(b.ctx, strings.TrimPrefix(m.Subject, prefix), m.Data)
	}); err != nil {
		return fmt.Errorf("subscribing to desired-state heads: %w", err)
	}
	return nil
}
