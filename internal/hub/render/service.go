package render

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/garymackenzie/blueprint/pkg/desired"
)

// Revision is a fleet's desired-state revision (#30) as a validated set.
type Revision struct {
	ID  int64
	Set *desired.Set
}

// ErrNoRevision means a fleet has no desired state yet.
var ErrNoRevision = errors.New("no desired-state revision")

// Revisions reads a fleet's head revision (#30's RevisionReader, adapted).
type Revisions interface {
	// Head returns the fleet's head revision, or ErrNoRevision.
	Head(ctx context.Context, fleet string) (Revision, error)
}

// Targets lists what to render from the inventory: every cluster, and
// every site for its nodes that haven't joined a cluster, each with its
// site's labels.
type Targets interface {
	Targets(ctx context.Context, fleet string) ([]desired.Target, error)
	// Target returns one target with its site's labels, or ErrNotFound.
	Target(ctx context.Context, id TargetID) (desired.Target, error)
}

// Publisher announces targets whose render changed (bp.render.<fleet>.
// <site>.<cluster|_> on NATS).
type Publisher interface {
	Rendered(ctx context.Context, changed []Result) error
}

// Cause is why a fleet is rendered again.
type Cause int

// Render causes.
const (
	// CauseHead: the head revision moved; rendered at once.
	CauseHead Cause = iota
	// CauseInventory: site labels changed or a cluster or node appeared;
	// debounced, since label edits come in bursts.
	CauseInventory
)

// Trigger asks for a fleet to be rendered.
type Trigger struct {
	Fleet string
	Cause Cause
}

// DefaultDebounce is how long inventory changes are collected before a
// fleet is rendered again (ADR-0024).
const DefaultDebounce = 5 * time.Second

// Service renders fleets into the Store and announces what changed. It
// holds no state that matters: a restarted hub renders every fleet again
// and announces only real changes.
type Service struct {
	Revisions Revisions
	Targets   Targets
	Store     Store
	Publisher Publisher
	Log       *slog.Logger
	// Debounce for CauseInventory; DefaultDebounce when zero.
	Debounce time.Duration

	mu        sync.Mutex
	renderers map[string]*fleetRenderer // the head's Renderer per fleet
}

type fleetRenderer struct {
	revision int64
	r        *Renderer
}

// Stats is what one fleet render did.
type Stats struct {
	Revision int64
	Targets  int
	Invalid  int
	Changed  int
}

// RenderFleet renders every target of fleet from its head revision, stores
// the results and announces the changed ones.
func (s *Service) RenderFleet(ctx context.Context, fleet string) (Stats, error) {
	rev, err := s.Revisions.Head(ctx, fleet)
	if err != nil {
		return Stats{}, fmt.Errorf("reading the head of %s: %w", fleet, err)
	}
	targets, err := s.Targets.Targets(ctx, fleet)
	if err != nil {
		return Stats{}, fmt.Errorf("listing the targets of %s: %w", fleet, err)
	}
	r := s.renderer(fleet, rev)
	results := make([]Result, len(targets))
	st := Stats{Revision: rev.ID, Targets: len(targets)}
	for i, t := range targets {
		results[i] = r.Render(t)
		if results[i].Status == StatusInvalid {
			st.Invalid++
		}
	}
	changed, err := s.Store.Put(ctx, fleet, rev.ID, results, true)
	if err != nil {
		return st, fmt.Errorf("storing the renders of %s: %w", fleet, err)
	}
	st.Changed = len(changed)
	if len(changed) > 0 {
		if err = s.Publisher.Rendered(ctx, changed); err != nil {
			return st, fmt.Errorf("announcing the renders of %s: %w", fleet, err)
		}
	}
	return st, nil
}

// renderer is the fleet's Renderer for rev, reused while the head stays
// the same so label changes re-render only chains not seen before.
func (s *Service) renderer(fleet string, rev Revision) *Renderer {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.renderers == nil {
		s.renderers = map[string]*fleetRenderer{}
	}
	fr, ok := s.renderers[fleet]
	if !ok || fr.revision != rev.ID {
		fr = &fleetRenderer{revision: rev.ID, r: NewRenderer(rev.Set)}
		s.renderers[fleet] = fr
	}
	return fr.r
}

// Explain traces path for one target from the fleet's head revision:
// every scope that set, overrode, removed or locked it (bp desired
// explain, the drift detail view).
func (s *Service) Explain(ctx context.Context, id TargetID, path desired.Path) ([]desired.TraceStep, error) {
	rev, err := s.Revisions.Head(ctx, id.Fleet)
	if err != nil {
		return nil, fmt.Errorf("reading the head of %s: %w", id.Fleet, err)
	}
	t, err := s.Targets.Target(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("finding %v: %w", id, err)
	}
	return rev.Set.Trace(t, path), nil
}

// Run renders fleets as triggers arrive until ctx ends or triggers is
// closed: a head change at once, inventory changes after Debounce. A fleet
// that fails to render is logged and rendered again on its next trigger.
func (s *Service) Run(ctx context.Context, triggers <-chan Trigger) error {
	debounce := s.Debounce
	if debounce <= 0 {
		debounce = DefaultDebounce
	}
	due := map[string]time.Time{} // fleets waiting for their debounce
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case tr, ok := <-triggers:
			if !ok {
				return nil
			}
			if tr.Cause == CauseHead {
				delete(due, tr.Fleet)
				s.renderLogged(ctx, tr.Fleet)
			} else if _, waiting := due[tr.Fleet]; !waiting {
				due[tr.Fleet] = time.Now().Add(debounce)
			}
		case now := <-timer.C:
			for fleet, at := range due {
				if !at.After(now) {
					delete(due, fleet)
					s.renderLogged(ctx, fleet)
				}
			}
		}
		resetTimer(timer, due)
	}
}

// resetTimer sets timer for the earliest of due, or stops it.
func resetTimer(timer *time.Timer, due map[string]time.Time) {
	timer.Stop()
	var next time.Time
	for _, at := range due {
		if next.IsZero() || at.Before(next) {
			next = at
		}
	}
	if !next.IsZero() {
		timer.Reset(time.Until(next))
	}
}

func (s *Service) renderLogged(ctx context.Context, fleet string) {
	log := s.Log
	if log == nil {
		log = slog.Default()
	}
	start := time.Now()
	st, err := s.RenderFleet(ctx, fleet)
	if errors.Is(err, ErrNoRevision) {
		log.DebugContext(ctx, "no desired state to render", "fleet", fleet)
		return
	}
	if err != nil {
		log.ErrorContext(ctx, "rendering desired state", "fleet", fleet, "err", err)
		return
	}
	log.InfoContext(ctx, "rendered desired state", "fleet", fleet, "revision", st.Revision,
		"targets", st.Targets, "invalid", st.Invalid, "changed", st.Changed, "took", time.Since(start))
}
