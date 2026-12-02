//go:build integration

package natsbus

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/gateway"
	"github.com/garymackenzie/blueprint/internal/hub/render"
)

func TestRenderTriggersAndEvents(t *testing.T) {
	url := natsURL(t)
	ctx := context.Background()
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	ns := "render" + hex.EncodeToString(suffix)
	b, err := Connect(ctx, url, "replica-a", slog.New(slog.DiscardHandler), Namespace(ns))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	triggers := make(chan render.Trigger, 8)
	if err = b.OnRenderTriggers(func(_ context.Context, tr render.Trigger) { triggers <- tr }); err != nil {
		t.Fatal(err)
	}
	if err = b.nc.Flush(); err != nil {
		t.Fatal(err)
	}
	next := func(what string) render.Trigger {
		t.Helper()
		select {
		case tr := <-triggers:
			return tr
		case <-time.After(5 * time.Second):
			t.Fatalf("no trigger for %s", what)
		}
		return render.Trigger{}
	}

	// A head change from the desired-state store (#30), under the namespace.
	if err = b.nc.Publish("bp.ns."+ns+".desired.head.retail", nil); err != nil {
		t.Fatal(err)
	}
	if tr := next("head"); tr != (render.Trigger{Fleet: "retail", Cause: render.CauseHead}) {
		t.Errorf("head trigger = %+v", tr)
	}
	if err = b.PublishInventoryChanged("lab"); err != nil {
		t.Fatal(err)
	}
	if tr := next("labels"); tr != (render.Trigger{Fleet: "lab", Cause: render.CauseInventory}) {
		t.Errorf("inventory trigger = %+v", tr)
	}
	// An agent connecting may be a new cluster or node.
	b.Connected(ctx, gateway.Conn{
		Identity: &agentv1.Identity{Fleet: "edge", Site: "s1", Cluster: "c1"}, SessionID: "x", Since: time.Now(),
		Mode: agentv1.AgentMode_AGENT_MODE_CLUSTER,
	})
	if tr := next("connect"); tr != (render.Trigger{Fleet: "edge", Cause: render.CauseInventory}) {
		t.Errorf("connect trigger = %+v", tr)
	}

	// Changed renders are announced per target.
	events := make(chan *nats.Msg, 4)
	sub, err := b.nc.ChanSubscribe("bp.ns."+ns+".render.>", events)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Unsubscribe() }()
	if err = b.nc.Flush(); err != nil {
		t.Fatal(err)
	}
	if err = b.Rendered(ctx, []render.Result{
		{ID: render.TargetID{Fleet: "retail", Site: "s1", Cluster: "c1"}, Status: render.StatusOK, Digest: "ab"},
		{ID: render.TargetID{Fleet: "retail", Site: "s2"}, Status: render.StatusInvalid, Digest: "cd"},
	}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct{ subject, digest string }{
		{"bp.ns." + ns + ".render.retail.s1.c1", "ab"},
		{"bp.ns." + ns + ".render.retail.s2._", "cd"},
	} {
		select {
		case m := <-events:
			var ev RenderedEvent
			if err = json.Unmarshal(m.Data, &ev); err != nil {
				t.Fatal(err)
			}
			if m.Subject != want.subject || ev.Digest != want.digest {
				t.Errorf("event on %s = %+v, want %s %s", m.Subject, ev, want.subject, want.digest)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no event on %s", want.subject)
		}
	}
	if got := (&Bus{}).RenderSubject(render.TargetID{Fleet: "f", Site: "s"}); got != "bp.render.f.s._" {
		t.Errorf("default subject = %s", got)
	}
}
