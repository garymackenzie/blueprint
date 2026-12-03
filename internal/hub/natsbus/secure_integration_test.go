//go:build integration

package natsbus

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/gateway"
	"github.com/garymackenzie/blueprint/internal/hub/ingest"
	"github.com/garymackenzie/blueprint/internal/hub/relays"
	"github.com/garymackenzie/blueprint/internal/hub/render"
	"github.com/garymackenzie/blueprint/internal/protocol/mcptunnel"
)

// secureNATS returns the URL and files of a NATS server that requires
// mutual TLS and gives the client certificate's user exactly the permissions
// in deploy/nats/hub-permissions.conf (scripts/nats-secure-test.sh). The
// server is the test's own: the default names are used.
func secureNATS(t *testing.T) (string, AuthConfig) {
	t.Helper()
	url := os.Getenv("BP_TEST_NATS_SECURE_URL")
	if url == "" {
		if os.Getenv("BP_REQUIRE_NATS_SECURE") == "1" {
			t.Fatal("BP_TEST_NATS_SECURE_URL is not set but BP_REQUIRE_NATS_SECURE=1")
		}
		t.Skip("BP_TEST_NATS_SECURE_URL not set (scripts/nats-secure-test.sh)")
	}
	return url, AuthConfig{CA: os.Getenv("BP_TEST_NATS_CA"), Cert: os.Getenv("BP_TEST_NATS_CERT"), Key: os.Getenv("BP_TEST_NATS_KEY")}
}

// TestHubPermissions runs everything the hub does on NATS with the
// documented least-privilege permissions, over mutual TLS. A subject or
// JetStream API the hub uses without it being in the permissions fails here.
func TestHubPermissions(t *testing.T) {
	url, auth := secureNATS(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	log := slog.New(slog.DiscardHandler)

	// The server really requires the client certificate.
	if nc, err := nats.Connect(url, nats.RootCAs(auth.CA)); err == nil {
		nc.Close()
		t.Fatal("connected without a client certificate")
	}

	a, err := Connect(ctx, url, "a", log, Auth(auth), RouteTTL(time.Minute))
	if err != nil {
		t.Fatalf("connecting with the hub's permissions: %v", err)
	}
	defer a.Close()
	b, err := Connect(ctx, url, "b", log, Auth(auth), RouteTTL(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	gwA := &fakeGateway{}
	if err = a.Attach(gwA); err != nil {
		t.Fatal(err)
	}
	if err = b.Attach(&fakeGateway{}); err != nil {
		t.Fatal(err)
	}

	// Routes: connect, look up, refresh, frames through the holding replica.
	id := &agentv1.Identity{Fleet: "secure", Site: "s", Cluster: "c"}
	c := gateway.Conn{Identity: id, SessionID: "s1", Since: time.Now(), Mode: agentv1.AgentMode_AGENT_MODE_CLUSTER}
	a.Connected(ctx, c)
	if err = b.Reachable(ctx, id); err != nil {
		t.Fatalf("route: %v", err)
	}
	before := revision(t, a, id)
	a.refreshPass(ctx, 0)
	if revision(t, a, id) == before {
		t.Fatal("route not refreshed")
	}
	if err = b.SendTo(id, &agentv1.Frame{Body: &agentv1.Frame_Ack{Ack: &agentv1.Ack{Seq: 1}}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "frame forwarded", func() bool { n, _ := gwA.counts(); return n == 1 })

	// MCP replies and tool-policy changes.
	stream := mcptunnel.NewStreamID()
	got := make(chan struct{}, 1)
	stop, err := b.ListenMCP(stream, func(*agentv1.Identity, *agentv1.McpMessage) { got <- struct{}{} })
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if err = a.PublishMCP(ctx, id, &agentv1.McpMessage{StreamId: stream, End: true}); err != nil {
		t.Fatal(err)
	}
	wait(ctx, t, got, "MCP reply")
	policy := make(chan struct{}, 1)
	if err = a.OnPolicyChanged(func(context.Context, string) { policy <- struct{}{} }); err != nil {
		t.Fatal(err)
	}
	if err = a.nc.Flush(); err != nil {
		t.Fatal(err)
	}
	if err = b.PublishPolicyChanged("secure"); err != nil {
		t.Fatal(err)
	}
	wait(ctx, t, policy, "policy change")
	head := make(chan struct{}, 1)
	if err = a.OnDesiredHead(func(context.Context, string, []byte) { head <- struct{}{} }); err != nil {
		t.Fatal(err)
	}
	if err = a.nc.Flush(); err != nil {
		t.Fatal(err)
	}
	if err = b.PublishDesiredHead("secure", []byte("{}")); err != nil {
		t.Fatal(err)
	}
	wait(ctx, t, head, "desired-state head change")

	// Desired-state render triggers and announcements (ADR-0024).
	trig := make(chan struct{}, 4)
	if err = a.OnRenderTriggers(func(context.Context, render.Trigger) { trig <- struct{}{} }); err != nil {
		t.Fatal(err)
	}
	if err = a.nc.Flush(); err != nil {
		t.Fatal(err)
	}
	if err = b.PublishInventoryChanged("secure"); err != nil {
		t.Fatal(err)
	}
	wait(ctx, t, trig, "inventory change")
	if err = b.nc.Publish(DesiredHeadPrefix+".secure", nil); err != nil {
		t.Fatal(err)
	}
	wait(ctx, t, trig, "head change")
	if err = b.Rendered(ctx, []render.Result{{ID: render.TargetID{Fleet: "secure", Site: "s"}, Status: render.StatusOK, Digest: "ab"}}); err != nil {
		t.Fatal(err)
	}
	if err = b.nc.Flush(); err != nil {
		t.Fatalf("publishing a render event: %v", err)
	}

	// Drift detection (ADR-0026): the render relay, the work stream and its
	// consumer, and report announcements.
	relayed := make(chan struct{}, 4)
	if err = a.OnRendered(func(context.Context, render.TargetID) { relayed <- struct{}{} }); err != nil {
		t.Fatal(err)
	}
	if err = a.nc.Flush(); err != nil {
		t.Fatal(err)
	}
	if err = b.Rendered(ctx, []render.Result{{ID: render.TargetID{Fleet: "secure", Site: "s"}, Status: render.StatusOK, Digest: "ab"}}); err != nil {
		t.Fatal(err)
	}
	wait(ctx, t, relayed, "render relayed to drift")
	src, err := a.DriftSource(ctx)
	if err != nil {
		t.Fatalf("drift stream: %v", err)
	}
	if err = b.EnqueueDrift(ctx, render.TargetID{Fleet: "secure", Site: "s"}); err != nil {
		t.Fatalf("queueing drift work: %v", err)
	}
	work, err := src.Next(ctx)
	if err != nil {
		t.Fatalf("taking drift work: %v", err)
	}
	work.Later(time.Millisecond)
	if work, err = src.Next(ctx); err != nil {
		t.Fatalf("taking delayed drift work: %v", err)
	}
	work.Done()
	if _, err = a.DriftPending(ctx); err != nil {
		t.Fatalf("drift pending: %v", err)
	}
	if err = a.DriftChanged(ctx, render.TargetID{Fleet: "secure", Site: "s"}, "cd", nil); err != nil {
		t.Fatal(err)
	}
	if err = a.nc.Flush(); err != nil {
		t.Fatalf("announcing a drift report: %v", err)
	}

	// The state stream, its ingest consumer and the lag metric.
	cctx, stopIngest := context.WithCancel(ctx)
	defer stopIngest()
	handled := make(chan struct{}, 1)
	ingestErr := make(chan error, 1)
	go func() {
		ingestErr <- b.ConsumeState(cctx, 1, func(context.Context, *agentv1.Identity, agentv1.AgentMode, *agentv1.Frame, int) ingest.Outcome {
			handled <- struct{}{}
			return ingest.Done
		})
	}()
	eventually(t, "state stream created", func() bool {
		_, sErr := b.js.Stream(ctx, b.stateStream)
		return sErr == nil
	})
	if err = a.PublishState(ctx, c, &agentv1.Frame{Body: &agentv1.Frame_Heartbeat{Heartbeat: &agentv1.Heartbeat{}}}); err != nil {
		t.Fatalf("publishing state: %v", err)
	}
	select {
	case <-handled:
	case err = <-ingestErr:
		t.Fatalf("ingest: %v", err)
	case <-ctx.Done():
		t.Fatal("state frame not handled")
	}
	if _, err = b.StateLag(ctx); err != nil {
		t.Fatalf("lag: %v", err)
	}

	// Site relays (ADR-0019): the bucket, compare-and-set and announcements.
	relaysA, err := a.SiteRelays(ctx)
	if err != nil {
		t.Fatalf("site-relays bucket: %v", err)
	}
	_, rev, err := relaysA.Get(ctx, "secure", "s") // the server may keep it from an earlier run
	if err != nil {
		t.Fatalf("reading a site relay: %v", err)
	}
	if _, err = relaysA.CompareAndSet(ctx, "secure", "s", relays.Assignment{Epoch: 1, Relay: id}, rev); err != nil {
		t.Fatalf("storing a site relay: %v", err)
	}
	stored, _, err := relaysA.Get(ctx, "secure", "s")
	if err != nil || stored.Epoch != 1 {
		t.Fatalf("reading a site relay: %+v %v", stored, err)
	}
	announced := make(chan struct{}, 1)
	relaysB, err := b.SiteRelays(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = relaysB.OnAnnounce(func(context.Context, string, string) { announced <- struct{}{} }); err != nil {
		t.Fatal(err)
	}
	if err = b.nc.Flush(); err != nil {
		t.Fatal(err)
	}
	if err = relaysA.Announce("secure", "s"); err != nil {
		t.Fatal(err)
	}
	wait(ctx, t, announced, "site relay announcement")

	// Disconnect removes the route.
	a.Disconnected(ctx, c, "bye")
	if _, err = b.Lookup(ctx, id); !errors.Is(err, jetstream.ErrKeyNotFound) && !errors.Is(err, jetstream.ErrKeyDeleted) {
		t.Fatalf("route not removed: %v", err)
	}

	// And nothing outside the permissions.
	if err = a.nc.Publish("bp.elsewhere", []byte("x")); err != nil {
		t.Fatal(err)
	}
	_ = a.nc.Flush()
	eventually(t, "a permissions violation", func() bool {
		last := a.nc.LastError()
		return last != nil && strings.Contains(strings.ToLower(last.Error()), "permissions violation")
	})
}

func wait(ctx context.Context, t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-ctx.Done():
		t.Fatalf("no %s", what)
	}
}
