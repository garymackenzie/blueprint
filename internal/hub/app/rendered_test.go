package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"github.com/garymackenzie/blueprint/internal/hub/desiredstore"
	"github.com/garymackenzie/blueprint/internal/hub/render"
	"github.com/garymackenzie/blueprint/pkg/desired"
)

type noRevisions struct{}

func (noRevisions) Head(context.Context, string) (render.Revision, error) {
	return render.Revision{}, render.ErrNoRevision
}

func (noRevisions) Fleets(context.Context) ([]string, error) { return nil, nil }

// fakeHeads is the desired-state service's head and the fleets that have
// one.
type fakeHeads struct {
	rev    desiredstore.Revision
	err    error
	fleets []string
}

func (f fakeHeads) Head(context.Context, string) (desiredstore.Revision, error) { return f.rev, f.err }

func (f fakeHeads) HeadFleets(context.Context) ([]string, error) { return f.fleets, f.err }

func TestHeadRevisions(t *testing.T) {
	t.Parallel()
	set := &desired.Set{}
	down := errors.New("postgres down")
	tests := []struct {
		name    string
		heads   fakeHeads
		want    render.Revision
		wantErr []error // errors.Is for each
		notErr  error   // and not this one
	}{
		{name: "head", heads: fakeHeads{rev: desiredstore.Revision{Meta: desiredstore.Meta{ID: 7}, Set: set}}, want: render.Revision{ID: 7, Set: set}},
		{name: "no revision", heads: fakeHeads{err: desiredstore.ErrNotFound}, wantErr: []error{render.ErrNoRevision}},
		{
			name:    "unreadable",
			heads:   fakeHeads{rev: desiredstore.Revision{Meta: desiredstore.Meta{ID: 7}}, err: fmt.Errorf("revision 7: %w", desiredstore.ErrUnreadable)},
			wantErr: []error{desiredstore.ErrUnreadable}, notErr: render.ErrNoRevision,
		},
		{name: "store down", heads: fakeHeads{err: down}, wantErr: []error{down}, notErr: render.ErrNoRevision},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := headRevisions{heads: tt.heads}.Head(context.Background(), "retail")
			for _, want := range tt.wantErr {
				if !errors.Is(err, want) {
					t.Errorf("err = %v, want %v", err, want)
				}
			}
			if len(tt.wantErr) == 0 && err != nil {
				t.Errorf("err = %v", err)
			}
			if tt.notErr != nil && errors.Is(err, tt.notErr) {
				t.Errorf("err = %v, must not be %v", err, tt.notErr)
			}
			if got != tt.want {
				t.Errorf("Head = %+v, want %+v", got, tt.want)
			}
		})
	}
	fleets, err := headRevisions{fleets: fakeHeads{fleets: []string{"a", "b"}}}.Fleets(context.Background())
	if err != nil || len(fleets) != 2 {
		t.Errorf("Fleets = %v, %v", fleets, err)
	}
}

// seenRevisions records the fleets the render service reads the head of.
type seenRevisions struct {
	fleets []string
	err    error
	seen   chan string
}

func (s seenRevisions) Head(_ context.Context, fleet string) (render.Revision, error) {
	s.seen <- fleet
	return render.Revision{}, render.ErrNoRevision
}

func (s seenRevisions) Fleets(context.Context) ([]string, error) { return s.fleets, s.err }

func TestDesiredStateRendersEveryHeadAtStart(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		src  seenRevisions
		want []string
	}{
		{name: "fleets with a head", src: seenRevisions{fleets: []string{"a", "b"}}, want: []string{"a", "b"}},
		{name: "listing fails", src: seenRevisions{err: errors.New("postgres down")}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			log := slog.New(slog.DiscardHandler)
			triggers := &renderTriggers{ch: make(chan render.Trigger, 1), log: log} // smaller than the fleets: waits, never drops
			tt.src.seen = make(chan string, 8)
			d := newDesiredState(nil, tt.src, nil, triggers, log)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- d.run(ctx) }()
			for _, want := range tt.want {
				if got := <-tt.src.seen; got != want {
					t.Errorf("rendered %q, want %q", got, want)
				}
			}
			// A head change on this hub without NATS renders the fleet too.
			newDesired(nil, nil, triggers, log).Events.HeadChanged(ctx, desiredstore.HeadChanged{Fleet: "c", Revision: 1})
			if got := <-tt.src.seen; got != "c" {
				t.Errorf("rendered %q after a head change, want c", got)
			}
			cancel()
			if err := <-done; err != nil {
				t.Errorf("run = %v", err)
			}
		})
	}
}

func TestDesiredStateWithoutARevisionSource(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	log := slog.New(slog.DiscardHandler)
	d := newDesiredState(nil, nil, nil, newRenderTriggers(log), log)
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
	d := newDesiredState(nil, noRevisions{}, nil, newRenderTriggers(log), log)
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
