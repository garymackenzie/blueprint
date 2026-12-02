//go:build integration

package natsbus

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/agentmcp"
	"github.com/garymackenzie/blueprint/internal/hub/gateway"
	"github.com/garymackenzie/blueprint/internal/hub/ingest"
	"github.com/garymackenzie/blueprint/internal/hub/natsbus/natstest"
)

func natsURL(t *testing.T) string {
	t.Helper()
	url := os.Getenv("BP_TEST_NATS_URL")
	if url == "" {
		if os.Getenv("BP_REQUIRE_NATS") == "1" {
			t.Fatal("BP_TEST_NATS_URL is not set but BP_REQUIRE_NATS=1")
		}
		t.Skip("BP_TEST_NATS_URL not set")
	}
	return url
}

// fakeGateway records what the bus asks of the local gateway.
type fakeGateway struct {
	mu      sync.Mutex
	sent    []*agentv1.Frame
	evicted []string
}

func (f *fakeGateway) Send(_ context.Context, _ *agentv1.Identity, fr *agentv1.Frame) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, fr)
	return nil
}

func (f *fakeGateway) Evict(_ *agentv1.Identity, session string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.evicted = append(f.evicted, session)
}

func (f *fakeGateway) counts() (int, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sent), append([]string{}, f.evicted...)
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	end := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(end) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRoutingEventsAndTakeover(t *testing.T) {
	url := natsURL(t)
	ctx := context.Background()
	log := slog.New(slog.DiscardHandler)
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	id := &agentv1.Identity{Fleet: "f" + hex.EncodeToString(suffix), Site: "bench", Node: "pi-1"}

	a, err := Connect(ctx, url, "replica-a", log)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Connect(ctx, url, "replica-b", log)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	gwA, gwB := &fakeGateway{}, &fakeGateway{}
	if err = a.Attach(gwA); err != nil {
		t.Fatal(err)
	}
	if err = b.Attach(gwB); err != nil {
		t.Fatal(err)
	}

	// A watcher sees connect and disconnect events.
	watcher, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	defer watcher.Close()
	events := make(chan Event, 8)
	if _, err = watcher.Subscribe(EventsPrefix+"."+tokens(id)+".*", func(m *nats.Msg) {
		var ev Event
		if json.Unmarshal(m.Data, &ev) == nil {
			events <- ev
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err = watcher.Flush(); err != nil {
		t.Fatal(err)
	}
	next := func() Event {
		t.Helper()
		select {
		case ev := <-events:
			return ev
		case <-time.After(5 * time.Second):
			t.Fatal("no event")
		}
		return Event{}
	}

	// Connect on replica A: route recorded, event published, frames delivered.
	a.Connected(ctx, gateway.Conn{Identity: id, SessionID: "s1", Since: time.Now()})
	if ev := next(); ev.Type != "connected" || ev.Replica != "replica-a" || ev.Session != "s1" || ev.Node != "pi-1" {
		t.Fatalf("connected event: %+v", ev)
	}
	r, err := a.Lookup(ctx, id)
	if err != nil || r.Replica != "replica-a" || r.Session != "s1" {
		t.Fatalf("route: %+v %v", r, err)
	}
	frame, err := proto.Marshal(&agentv1.Frame{Body: &agentv1.Frame_Ack{Ack: &agentv1.Ack{Seq: 3}}})
	if err != nil {
		t.Fatal(err)
	}
	if err = watcher.Publish(SubjectTo(id), frame); err != nil {
		t.Fatal(err)
	}
	if err = watcher.Publish(SubjectTo(id), []byte("not a frame")); err != nil { // dropped, not forwarded
		t.Fatal(err)
	}
	eventually(t, "frame delivered to the holding replica", func() bool { n, _ := gwA.counts(); return n == 1 })
	if n, _ := gwB.counts(); n != 0 {
		t.Fatal("frame delivered to a replica that doesn't hold the tunnel")
	}

	// The agent reconnects to replica B: A evicts its stale tunnel, route moves.
	b.Connected(ctx, gateway.Conn{Identity: id, SessionID: "s2", Since: time.Now()})
	next() // B's connected event
	eventually(t, "replica A told to evict", func() bool { _, ev := gwA.counts(); return len(ev) == 1 && ev[0] == "s2" })
	// B saw A's earlier connect (s1) too; a gateway ignores an eviction for a
	// session it doesn't hold. B must never be asked to evict its own s2.
	if _, ev := gwB.counts(); slices.Contains(ev, "s2") {
		t.Fatalf("replica B asked to evict its own tunnel: %v", ev)
	}
	if r, err = a.Lookup(ctx, id); err != nil || r.Replica != "replica-b" {
		t.Fatalf("route after takeover: %+v %v", r, err)
	}

	// A's late disconnect must not remove B's route; B's does.
	a.Disconnected(ctx, gateway.Conn{Identity: id, SessionID: "s1"}, "taken over")
	if ev := next(); ev.Type != "disconnected" || ev.Reason != "taken over" {
		t.Fatalf("disconnected event: %+v", ev)
	}
	if r, err = a.Lookup(ctx, id); err != nil || r.Replica != "replica-b" {
		t.Fatalf("stale disconnect removed the live route: %+v %v", r, err)
	}
	b.Disconnected(ctx, gateway.Conn{Identity: id, SessionID: "s2"}, "bye")
	next()
	if _, err = a.Lookup(ctx, id); !errors.Is(err, jetstream.ErrKeyNotFound) && !errors.Is(err, jetstream.ErrKeyDeleted) {
		t.Fatalf("route not removed: %v", err)
	}

	// The agent comes back to A (s3). A late "connected" for B's old s2,
	// delivered after that, must not evict A's newer tunnel: the routing
	// table says A holds it.
	a.Connected(ctx, gateway.Conn{Identity: id, SessionID: "s3", Since: time.Now()})
	next()
	_, before := gwA.counts()
	late, err := json.Marshal(Event{Type: "connected", Fleet: id.GetFleet(), Site: id.GetSite(), Node: id.GetNode(), Replica: "replica-b", Session: "s2"})
	if err != nil {
		t.Fatal(err)
	}
	if err = watcher.Publish(EventsPrefix+"."+tokens(id)+".connected", late); err != nil {
		t.Fatal(err)
	}
	next() // the late event itself
	if err = a.nc.Flush(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if _, after := gwA.counts(); len(after) != len(before) {
		t.Fatalf("stale connected event evicted the newer tunnel: %v", after)
	}

	// A late disconnect of an older session on the same replica keeps the
	// new session's frame subscription.
	a.Disconnected(ctx, gateway.Conn{Identity: id, SessionID: "s1"}, "late")
	next()
	sentBefore, _ := gwA.counts()
	if err = watcher.Publish(SubjectTo(id), frame); err != nil {
		t.Fatal(err)
	}
	eventually(t, "frame still delivered to s3", func() bool { n, _ := gwA.counts(); return n == sentBefore+1 })
	a.Disconnected(ctx, gateway.Conn{Identity: id, SessionID: "s3"}, "bye")
	next()

	if SubjectTo(&agentv1.Identity{Fleet: "f", Site: "s", Cluster: "c"}) != "bp.agent.to.f.s.c._" {
		t.Fatal("subject for a cluster agent")
	}
}

func TestStateStreamIngest(t *testing.T) {
	url := natsURL(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	log := slog.New(slog.DiscardHandler)
	ns := natstest.Namespace(t, url, "t") // a stream of its own: tests share the NATS server
	if _, err := Connect(ctx, url, "x", log, Namespace("Bad.NS")); err == nil {
		t.Fatal("invalid namespace accepted")
	}
	b, err := Connect(ctx, url, "replica-s", log, Namespace(ns))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	suffix := make([]byte, 4)
	if _, err = rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	fleet := "st" + hex.EncodeToString(suffix)
	node := &agentv1.Identity{Fleet: fleet, Site: "s1", Node: "pi-1"}
	clusterID := &agentv1.Identity{Fleet: fleet, Site: "s1", Cluster: "edge"}

	type seen struct {
		id      *agentv1.Identity
		mode    agentv1.AgentMode
		attempt int
		gen     uint64
	}
	var mu sync.Mutex
	var got []seen
	handler := func(_ context.Context, id *agentv1.Identity, mode agentv1.AgentMode, f *agentv1.Frame, attempt int) ingest.Outcome {
		if id.GetFleet() != fleet {
			return ingest.Done // another run's leftovers
		}
		mu.Lock()
		got = append(got, seen{id, mode, attempt, f.GetHeartbeat().GetGeneration()})
		mu.Unlock()
		switch f.GetHeartbeat().GetGeneration() {
		case 2: // retried until the third delivery
			if attempt < 3 {
				return ingest.Retry
			}
		case 3: // dropped: never redelivered
			return ingest.Drop
		}
		return ingest.Done
	}
	done := make(chan error, 1)
	go func() {
		done <- b.ConsumeState(ctx, 2, handler)
	}()

	hb := func(gen uint64) *agentv1.Frame {
		return &agentv1.Frame{Body: &agentv1.Frame_Heartbeat{Heartbeat: &agentv1.Heartbeat{Generation: gen}}}
	}
	eventually(t, "stream ready", func() bool {
		return b.PublishState(ctx, gateway.Conn{Identity: node, Mode: agentv1.AgentMode_AGENT_MODE_NODE}, hb(1)) == nil
	})
	for _, p := range []struct {
		id   *agentv1.Identity
		mode agentv1.AgentMode
		gen  uint64
	}{{node, agentv1.AgentMode_AGENT_MODE_NODE, 2}, {node, agentv1.AgentMode_AGENT_MODE_NODE, 3}, {clusterID, agentv1.AgentMode_AGENT_MODE_CLUSTER, 4}} {
		if err = b.PublishState(ctx, gateway.Conn{Identity: p.id, Mode: p.mode}, hb(p.gen)); err != nil {
			t.Fatal(err)
		}
	}
	// A malformed message on the stream is discarded, not retried.
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	if err = nc.Publish("bp.ns."+ns+".state."+fleet+".s1._.pi-1", []byte("not a frame")); err != nil {
		t.Fatal(err)
	}

	count := func(gen uint64) (n, maxAttempt int, last seen) {
		mu.Lock()
		defer mu.Unlock()
		for _, s := range got {
			if s.gen == gen {
				n++
				maxAttempt = max(maxAttempt, s.attempt)
				last = s
			}
		}
		return
	}
	eventually(t, "retried frame applied on its third delivery", func() bool { _, a, _ := count(2); return a == 3 })
	eventually(t, "cluster agent frame", func() bool { n, _, _ := count(4); return n == 1 })
	if _, _, s := count(4); s.id.GetCluster() != "edge" || s.id.GetNode() != "" || s.mode != agentv1.AgentMode_AGENT_MODE_CLUSTER {
		t.Fatalf("identity and mode from the subject and header: %+v", s)
	}
	time.Sleep(1500 * time.Millisecond) // a dropped frame would be back by now
	if n, _, _ := count(3); n != 1 {
		t.Fatalf("dropped frame handled %d times", n)
	}
	if n, _, _ := count(1); n < 1 {
		t.Fatal("first frame not handled")
	}
	if _, err = b.StateLag(ctx); err != nil {
		t.Fatal(err)
	}

	// SendTo reaches whoever serves the agent's subject.
	sub, err := nc.SubscribeSync(b.SubjectTo(node))
	if err != nil {
		t.Fatal(err)
	}
	if err = nc.Flush(); err != nil {
		t.Fatal(err)
	}
	if b.SubjectTo(node) == SubjectTo(node) || b.EventSubject(node, "connected") == EventsPrefix+"."+tokens(node)+".connected" {
		t.Fatal("namespaced bus uses default subjects")
	}
	if err = b.SendTo(node, &agentv1.Frame{Body: &agentv1.Frame_Resync{Resync: &agentv1.ResyncRequest{Reason: agentv1.ResyncRequest_REASON_HASH_MISMATCH}}}); err != nil {
		t.Fatal(err)
	}
	m, err := sub.NextMsg(5 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	f := &agentv1.Frame{}
	if err = proto.Unmarshal(m.Data, f); err != nil || f.GetResync().GetReason() != agentv1.ResyncRequest_REASON_HASH_MISMATCH {
		t.Fatalf("frame via SendTo: %v %v", f, err)
	}

	cancel()
	if err = <-done; err != nil {
		t.Fatalf("workers: %v", err)
	}
}

func TestSubjectFullDetected(t *testing.T) {
	url := natsURL(t)
	ctx := context.Background()
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	suffix := make([]byte, 4)
	if _, err = rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	name := "FULL-" + hex.EncodeToString(suffix)
	if _, err = js.CreateStream(ctx, jetstream.StreamConfig{
		Name: name, Subjects: []string{"bp.fulltest." + name + ".>"}, Storage: jetstream.MemoryStorage,
		MaxMsgsPerSubject: 1, Discard: jetstream.DiscardNew, DiscardNewPerSubject: true,
	}); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = js.DeleteStream(ctx, name) }()
	subject := "bp.fulltest." + name + ".a"
	if _, err = js.Publish(ctx, subject, []byte("1")); err != nil {
		t.Fatal(err)
	}
	_, err = js.Publish(ctx, subject, []byte("2"))
	if err == nil || !subjectFull(err) {
		t.Fatalf("full subject not recognised: %v", err)
	}
	if subjectFull(errors.New("maximum messages per subject")) {
		t.Fatal("a plain error matched")
	}
}

func TestMCPRouting(t *testing.T) {
	url := natsURL(t)
	ctx := context.Background()
	log := slog.New(slog.DiscardHandler)
	ns := natstest.Namespace(t, url, "mcp-")
	holder, err := Connect(ctx, url, "a", log, Namespace(ns))
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	caller, err := Connect(ctx, url, "b", log, Namespace(ns))
	if err != nil {
		t.Fatal(err)
	}
	defer caller.Close()
	gw := &fakeGateway{}
	if err = holder.Attach(gw); err != nil {
		t.Fatal(err)
	}
	id := &agentv1.Identity{Fleet: "retail", Site: "lyon", Cluster: "edge"}

	// Offline until a replica holds the tunnel; then reachable from any replica.
	if err = caller.Reachable(ctx, id); !errors.Is(err, agentmcp.ErrAgentOffline) {
		t.Fatalf("Reachable before connect: %v", err)
	}
	holder.Connected(ctx, gateway.Conn{Identity: id, SessionID: "s1", Since: time.Now()})
	if err = caller.Reachable(ctx, id); err != nil {
		t.Fatalf("Reachable: %v", err)
	}

	// Caller → agent: an MCP frame reaches the holding replica's gateway.
	stream := "0123456789abcdef0123456789abcdef"
	if err = caller.SendMCP(ctx, id, &agentv1.McpMessage{StreamId: stream, Jsonrpc: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the frame at the holding gateway", func() bool { n, _ := gw.counts(); return n == 1 })
	gw.mu.Lock()
	if gw.sent[0].GetMcp().GetStreamId() != stream {
		t.Fatalf("forwarded %v", gw.sent[0])
	}
	gw.mu.Unlock()

	// Agent → caller: published with the tunnel's identity.
	type reply struct {
		from *agentv1.Identity
		m    *agentv1.McpMessage
	}
	got := make(chan reply, 4)
	stop, err := caller.ListenMCP(stream, func(from *agentv1.Identity, m *agentv1.McpMessage) { got <- reply{from, m} })
	if err != nil {
		t.Fatal(err)
	}
	if err = holder.PublishMCP(ctx, id, &agentv1.McpMessage{StreamId: stream, Jsonrpc: []byte(`{"ok":1}`)}); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-got:
		if !proto.Equal(r.from, id) || string(r.m.GetJsonrpc()) != `{"ok":1}` {
			t.Fatalf("got %v %v", r.from, r.m)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reply not received")
	}

	// Malformed messages (no identity header, wrong stream in the body) are dropped.
	if err = holder.nc.Publish(holder.mcpPrefix+"."+stream, []byte("junk")); err != nil {
		t.Fatal(err)
	}
	other, _ := proto.Marshal(&agentv1.McpMessage{StreamId: "ffffffffffffffffffffffffffffffff"})
	msg := &nats.Msg{Subject: holder.mcpPrefix + "." + stream, Data: other, Header: nats.Header{}}
	msg.Header.Set(agentHeader, tokens(id))
	if err = holder.nc.PublishMsg(msg); err != nil {
		t.Fatal(err)
	}
	_ = holder.nc.Flush()
	stop()
	select {
	case r := <-got:
		t.Fatalf("malformed message delivered: %v", r.m)
	case <-time.After(200 * time.Millisecond):
	}

	// Stream IDs must be safe subject tokens.
	if _, err = caller.ListenMCP("a.>", func(*agentv1.Identity, *agentv1.McpMessage) {}); err == nil {
		t.Fatal("listened on a wildcard")
	}
	if err = holder.PublishMCP(ctx, id, &agentv1.McpMessage{StreamId: "*"}); err == nil {
		t.Fatal("published on a wildcard")
	}
}

func TestPolicyChanged(t *testing.T) {
	url := natsURL(t)
	ctx := context.Background()
	log := slog.New(slog.DiscardHandler)
	ns := natstest.Namespace(t, url, "pol-")
	a, err := Connect(ctx, url, "a", log, Namespace(ns))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Connect(ctx, url, "b", log, Namespace(ns))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	got := make(chan string, 2)
	for _, bus := range []*Bus{a, b} {
		if err = bus.OnPolicyChanged(func(_ context.Context, fleet string) { got <- fleet }); err != nil {
			t.Fatal(err)
		}
	}
	_ = a.nc.Flush()
	_ = b.nc.Flush()
	if err = a.PublishPolicyChanged("retail"); err != nil {
		t.Fatal(err)
	}
	for range 2 { // every replica hears it, the publisher too
		select {
		case f := <-got:
			if f != "retail" {
				t.Fatalf("fleet = %q", f)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("policy change not heard on every replica")
		}
	}
}

func TestDesiredHead(t *testing.T) {
	url := natsURL(t)
	ctx := context.Background()
	log := slog.New(slog.DiscardHandler)
	ns := natstest.Namespace(t, url, "des-")
	a, err := Connect(ctx, url, "a", log, Namespace(ns))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := Connect(ctx, url, "b", log, Namespace(ns))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	type msg struct{ fleet, payload string }
	got := make(chan msg, 1)
	if err = b.OnDesiredHead(func(_ context.Context, fleet string, p []byte) { got <- msg{fleet, string(p)} }); err != nil {
		t.Fatal(err)
	}
	_ = b.nc.Flush()
	if err = a.PublishDesiredHead("retail", []byte(`{"revision":7}`)); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-got:
		if m.fleet != "retail" || m.payload != `{"revision":7}` {
			t.Fatalf("got %+v", m)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("head change not heard")
	}
}
