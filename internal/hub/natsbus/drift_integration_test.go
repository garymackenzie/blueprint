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

	"github.com/garymackenzie/blueprint/internal/hub/drift"
	"github.com/garymackenzie/blueprint/internal/hub/render"
)

func driftBuses(t *testing.T) (*Bus, *Bus, string) {
	t.Helper()
	url := natsURL(t)
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	ns := "drift" + hex.EncodeToString(suffix)
	log := slog.New(slog.DiscardHandler)
	a, err := Connect(t.Context(), url, "a", log, Namespace(ns))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(a.Close)
	b, err := Connect(t.Context(), url, "b", log, Namespace(ns))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(b.Close)
	t.Cleanup(func() { _ = a.js.DeleteStream(context.WithoutCancel(t.Context()), a.driftStream()) })
	return a, b, ns
}

func nextWork(t *testing.T, src drift.Source, within time.Duration) (drift.Work, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), within)
	defer cancel()
	w, err := src.Next(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false
		}
		t.Fatalf("Next: %v", err)
	}
	return w, true
}

// The design's open point (ADR-0026): a work-queue stream with one message
// per subject collapses triggers, and a trigger during a check is not lost.
func TestDriftWorkCollapses(t *testing.T) {
	a, b, _ := driftBuses(t)
	ctx := t.Context()
	src, err := a.DriftSource(ctx)
	if err != nil {
		t.Fatalf("creating the drift stream: %v", err)
	}
	if _, err = b.DriftSource(ctx); err != nil { // a second replica, same consumer
		t.Fatal(err)
	}
	x := render.TargetID{Fleet: "retail", Site: "s1"}
	y := render.TargetID{Fleet: "retail", Site: "s2", Cluster: "edge"}

	for range 100 {
		if err = b.EnqueueDrift(ctx, x); err != nil {
			t.Fatal(err)
		}
	}
	if err = a.EnqueueDrift(ctx, y); err != nil {
		t.Fatal(err)
	}
	if n, pErr := a.DriftPending(ctx); pErr != nil || n != 2 {
		t.Fatalf("pending = %d, %v; want 2", n, pErr)
	}
	got := map[render.TargetID]drift.Work{}
	for range 2 {
		w, ok := nextWork(t, src, 5*time.Second)
		if !ok {
			t.Fatalf("only %d jobs", len(got))
		}
		got[w.Target()] = w
	}
	if got[x] == nil || got[y] == nil {
		t.Fatalf("jobs for %v", got)
	}
	if w, ok := nextWork(t, src, 3*time.Second); ok {
		t.Fatalf("100 triggers gave more than one job: %v", w.Target())
	}

	// A trigger while x is being checked: the old job's ack does nothing,
	// and the new job is still delivered.
	if err = b.EnqueueDrift(ctx, x); err != nil {
		t.Fatal(err)
	}
	got[x].Done()
	got[y].Done()
	w, ok := nextWork(t, src, 5*time.Second)
	if !ok || w.Target() != x {
		t.Fatalf("the trigger during the check was lost (%v)", ok)
	}

	// Later hands it back after the delay.
	start := time.Now()
	w.Later(time.Second)
	if w, ok = nextWork(t, src, 5*time.Second); !ok || w.Target() != x || time.Since(start) < 900*time.Millisecond {
		t.Fatalf("delayed work: %v after %v", ok, time.Since(start))
	}
	w.Done()
	if w, ok := nextWork(t, src, 3*time.Second); ok {
		t.Fatalf("work left after done: %v", w.Target())
	}
}

func TestDriftRenderRelayAndChanged(t *testing.T) {
	a, b, ns := driftBuses(t)
	ctx := t.Context()
	relayed := make(chan render.TargetID, 4)
	for _, bus := range []*Bus{a, b} {
		if err := bus.OnRendered(func(_ context.Context, id render.TargetID) { relayed <- id }); err != nil {
			t.Fatal(err)
		}
		if err := bus.nc.Flush(); err != nil {
			t.Fatal(err)
		}
	}
	id := render.TargetID{Fleet: "retail", Site: "s1"}
	if err := a.Rendered(ctx, []render.Result{{ID: id, Status: render.StatusOK, Digest: "ab"}}); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-relayed:
		if got != id {
			t.Errorf("relayed %v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("render event not relayed")
	}
	select {
	case got := <-relayed:
		t.Fatalf("relayed twice (%v): the queue group should pick one replica", got)
	case <-time.After(300 * time.Millisecond):
	}

	events := make(chan *nats.Msg, 1)
	sub, err := b.nc.ChanSubscribe("bp.ns."+ns+".drift.changed.>", events)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Unsubscribe() }()
	if err = b.nc.Flush(); err != nil {
		t.Fatal(err)
	}
	layers := []drift.LayerSummary{{Layer: 2, Drifted: 1}}
	if err = a.DriftChanged(ctx, id, "cd", layers); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-events:
		var ev DriftChangedEvent
		if m.Subject != "bp.ns."+ns+".drift.changed.retail.s1._" || json.Unmarshal(m.Data, &ev) != nil || ev.Digest != "cd" || ev.ID != id {
			t.Errorf("event %s %s", m.Subject, m.Data)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no drift event")
	}
}

func TestTargetFromSubject(t *testing.T) {
	t.Parallel()
	for subject, want := range map[string]*render.TargetID{
		"p.f.s._":   {Fleet: "f", Site: "s"},
		"p.f.s.c":   {Fleet: "f", Site: "s", Cluster: "c"},
		"p.f.s":     nil,
		"p.f.s.c.n": nil,
		"q.f.s.c":   nil,
		"p.f..c":    nil,
		"p.f.s.":    nil,
		"pp.f.s.c":  nil,
		"p.f.s.c.":  nil,
		"p..f.s":    nil,
		"p.f.s._._": nil,
	} {
		got, ok := targetFromSubject("p", subject)
		if (want == nil) == ok || (ok && got != *want) {
			t.Errorf("%q = %+v, %v", subject, got, ok)
		}
	}
}
