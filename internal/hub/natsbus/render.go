package natsbus

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/nats-io/nats.go"

	"github.com/garymackenzie/blueprint/internal/hub/render"
)

// Subjects of desired-state rendering (#31, ADR-0024). Under a namespace
// they move to bp.ns.<ns>.<rest>.
const (
	// DesiredHeadPrefix: bp.desired.head.<fleet>, published by the
	// desired-state store (#30) when a fleet's head moves.
	DesiredHeadPrefix = "bp.desired.head"
	// InventoryChangedPrefix: bp.inventory.changed.<fleet>, published when a
	// site's labels change.
	InventoryChangedPrefix = "bp.inventory.changed"
	// RenderPrefix: bp.render.<fleet>.<site>.<cluster|_>, a RenderedEvent
	// for each target whose render changed; the drift engine (#33) listens.
	RenderPrefix = "bp.render"
)

// RenderedEvent announces a target's new render.
type RenderedEvent struct {
	ID     render.TargetID `json:"id"`
	Status render.Status   `json:"status"`
	Digest string          `json:"digest"`
}

// subject puts a name under the bus's namespace, if any.
func (b *Bus) subject(name string) string {
	if b.namespace == "" {
		return name
	}
	return "bp.ns." + b.namespace + "." + strings.TrimPrefix(name, "bp.")
}

// RenderSubject is where a target's render changes are announced.
func (b *Bus) RenderSubject(id render.TargetID) string {
	cluster := id.Cluster
	if cluster == "" {
		cluster = "_"
	}
	return b.subject(RenderPrefix) + "." + id.Fleet + "." + id.Site + "." + cluster
}

// Rendered implements render.Publisher.
func (b *Bus) Rendered(_ context.Context, changed []render.Result) error {
	for _, r := range changed {
		data, err := json.Marshal(RenderedEvent{ID: r.ID, Status: r.Status, Digest: r.Digest})
		if err != nil {
			return fmt.Errorf("encoding a render event: %w", err)
		}
		if err = b.nc.Publish(b.RenderSubject(r.ID), data); err != nil {
			return fmt.Errorf("announcing the render of %v: %w", r.ID, err)
		}
	}
	return nil
}

// PublishInventoryChanged announces that fleet's inventory (site labels)
// changed, so its targets are rendered again.
func (b *Bus) PublishInventoryChanged(fleet string) error {
	if err := b.nc.Publish(b.subject(InventoryChangedPrefix)+"."+fleet, nil); err != nil {
		return fmt.Errorf("announcing an inventory change: %w", err)
	}
	return nil
}

// OnRenderTriggers calls fn for each reason to render a fleet again, on any
// replica, until the bus closes: a head change (#30), an inventory change,
// or an agent connecting (a cluster or node may be new). fn runs on NATS's
// dispatcher: it should return quickly.
func (b *Bus) OnRenderTriggers(fn func(ctx context.Context, t render.Trigger)) error {
	last := func(subject string) string { return subject[strings.LastIndexByte(subject, '.')+1:] }
	subs := []struct {
		subject string
		handle  nats.MsgHandler
	}{
		{b.subject(DesiredHeadPrefix) + ".*", func(m *nats.Msg) {
			fn(b.ctx, render.Trigger{Fleet: last(m.Subject), Cause: render.CauseHead})
		}},
		{b.subject(InventoryChangedPrefix) + ".*", func(m *nats.Msg) {
			fn(b.ctx, render.Trigger{Fleet: last(m.Subject), Cause: render.CauseInventory})
		}},
		{b.eventsPrefix + ".>", func(m *nats.Msg) {
			var ev Event
			if json.Unmarshal(m.Data, &ev) == nil && ev.Type == "connected" && ev.Fleet != "" {
				fn(b.ctx, render.Trigger{Fleet: ev.Fleet, Cause: render.CauseInventory})
			}
		}},
	}
	for _, s := range subs {
		if _, err := b.nc.Subscribe(s.subject, s.handle); err != nil {
			return fmt.Errorf("subscribing to %s: %w", s.subject, err)
		}
	}
	return nil
}
