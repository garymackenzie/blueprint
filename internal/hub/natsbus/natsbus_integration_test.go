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
	"github.com/garymackenzie/blueprint/internal/hub/gateway"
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
