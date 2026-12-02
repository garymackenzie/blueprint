package app

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/garymackenzie/blueprint/internal/hub/render"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

type noRevisions struct{}

func (noRevisions) Head(context.Context, string) (render.Revision, error) {
	return render.Revision{}, render.ErrNoRevision
}

func TestDesiredStateWithoutARevisionSource(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	d := newDesiredState(nil, nil, nil, slog.New(slog.DiscardHandler))
	if d.svc != nil {
		t.Fatal("a render service without revisions")
	}
	if _, err := d.api.Explain(ctx, render.TargetID{Fleet: "f", Site: "s"}, desired.Path{"os"}); !errors.Is(err, render.ErrNoRevision) {
		t.Errorf("Explain = %v", err)
	}
	d.labelsChanged(ctx, "f")
	if len(d.triggers.ch) != 0 {
		t.Errorf("a label change queued a render with nothing to render it")
	}
	if err := d.run(ctx); err != nil {
		t.Errorf("run = %v", err)
	}
}

func TestDesiredStateRendersOnLabelChanges(t *testing.T) {
	t.Parallel()
	log := slog.New(slog.DiscardHandler)
	d := newDesiredState(nil, noRevisions{}, nil, log)
	if d.svc == nil || d.api.svc != d.svc {
		t.Fatal("no render service with a revision source")
	}
	if _, ok := d.svc.Publisher.(logPublisher); !ok {
		t.Errorf("publisher without NATS = %T", d.svc.Publisher)
	}
	ctx, cancel := context.WithCancel(context.Background())
	d.labelsChanged(ctx, "f")
	if got := <-d.triggers.ch; got != (render.Trigger{Fleet: "f", Cause: render.CauseInventory}) {
		t.Errorf("trigger = %+v", got)
	}
	if _, err := d.api.Explain(ctx, render.TargetID{Fleet: "f", Site: "s"}, desired.Path{"os"}); !errors.Is(err, render.ErrNoRevision) {
		t.Errorf("Explain = %v", err)
	}
	if err := (logPublisher{log: log}).Rendered(ctx, []render.Result{{}}); err != nil {
		t.Error(err)
	}
	cancel()
	if err := d.run(ctx); err != nil {
		t.Errorf("run after cancel = %v", err)
	}
}

func TestRenderTriggersDropWhenFull(t *testing.T) {
	t.Parallel()
	r := newRenderTriggers(slog.New(slog.DiscardHandler))
	for range cap(r.ch) + 3 {
		r.queue(context.Background(), render.Trigger{Fleet: "f"})
	}
	if len(r.ch) != cap(r.ch) {
		t.Errorf("queued %d of %d", len(r.ch), cap(r.ch))
	}
}
