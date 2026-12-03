package drift

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/garymackenzie/blueprint/internal/hub/invariants"
	"github.com/garymackenzie/blueprint/internal/hub/render"
)

// Inputs reads targets' inputs (store.DriftInputs). Nothing rendered is
// render.ErrNotFound.
type Inputs interface {
	// Probe reads the cheap part of id's input, and when the first change
	// from its agents after since was stored.
	Probe(ctx context.Context, id render.TargetID, since time.Time) (Probe, error)
	// Load reads id's full input in one snapshot.
	Load(ctx context.Context, id render.TargetID) (Loaded, error)
}

// Reports keeps current reports and their history (store.DriftReports).
type Reports interface {
	// Previous is what is kept of id's last run.
	Previous(ctx context.Context, id render.TargetID) (Previous, error)
	// Put stores s, and reports whether its digest or status changed.
	Put(ctx context.Context, s Stored) (bool, error)
	// Touch records a run at at that found the input unchanged.
	Touch(ctx context.Context, id render.TargetID, at time.Time) error
}

// Locker runs fn holding id's lock, so two replicas never compare one
// target at once; false, without running fn, if another holds it.
type Locker interface {
	TryWithTarget(ctx context.Context, id render.TargetID, fn func(ctx context.Context) error) (bool, error)
}

// Publisher announces reports whose digest changed (bp.drift.changed.*).
type Publisher interface {
	DriftChanged(ctx context.Context, id render.TargetID, digest string, layers []LayerSummary) error
}

// Work is one queued request to check a target. The queue holds at most
// one per target, so repeated triggers collapse into one.
type Work interface {
	Target() render.TargetID
	// Done: handled; the request is removed.
	Done()
	// Later: handle it again after the delay (cooldown, lock busy, error).
	Later(after time.Duration)
}

// Source hands out work: the in-process Queue, or the NATS work queue.
type Source interface {
	// Next blocks for the next request, or returns ctx's error.
	Next(ctx context.Context) (Work, error)
}

// Result is what one run did, for the runs metric.
type Result string

// Run results.
const (
	ResultChanged   Result = "changed"   // a new report was stored
	ResultUnchanged Result = "unchanged" // compared or skipped, same report
	ResultInvalid   Result = "invalid"   // the desired state doesn't render
	ResultSkipped   Result = "skipped"   // nothing rendered for the target
	ResultDeferred  Result = "deferred"  // cooldown, or another replica holds it
	ResultError     Result = "error"
)

// Timing defaults (ADR-0026).
const (
	// DefaultMinInterval: a target is compared at most this often (Q6).
	DefaultMinInterval = 10 * time.Second
	// LockRetry is the delay when another replica is comparing a target.
	LockRetry = 2 * time.Second
	// ErrorRetry is the delay after a store error.
	ErrorRetry = 5 * time.Second
	// maxChecklists bounds the prepared checklists kept by digest.
	maxChecklists = 256
)

// Service compares targets as work arrives and keeps their reports. It
// holds no state that matters: a restarted hub's sweep finds what it
// missed.
type Service struct {
	Inputs    Inputs
	Reports   Reports
	Locker    Locker
	Publisher Publisher
	// Library holds the invariant rules; nil uses invariants.Builtin().
	Library *invariants.Library
	Log     *slog.Logger
	Metrics *Metrics // optional
	// MinInterval between runs for one target; DefaultMinInterval if zero.
	MinInterval time.Duration
	// Now is the clock; time.Now if nil.
	Now func() time.Time

	mu         sync.Mutex
	checklists map[string]*Checklist
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) log() *slog.Logger {
	if s.Log == nil {
		return slog.Default()
	}
	return s.Log
}

// Run handles work from src on workers goroutines until ctx ends.
func (s *Service) Run(ctx context.Context, src Source, workers int) error {
	g, gctx := errgroup.WithContext(ctx)
	for range max(workers, 1) {
		g.Go(func() error {
			for {
				w, err := src.Next(gctx)
				if err != nil {
					return fmt.Errorf("taking drift work: %w", err)
				}
				s.Handle(gctx, w)
			}
		})
	}
	if err := g.Wait(); err != nil && ctx.Err() == nil {
		return err
	}
	return nil // stopping; work not settled is handed out again
}

// Handle checks one target and settles its work: done, or again later.
func (s *Service) Handle(ctx context.Context, w Work) Result {
	id := w.Target()
	var (
		res   Result
		after time.Duration
	)
	locked, err := s.Locker.TryWithTarget(ctx, id, func(ctx context.Context) error {
		var err error
		res, after, err = s.check(ctx, id)
		return err
	})
	switch {
	case errors.Is(err, ErrNotComparable):
		// Retrying won't help; a new render brings the target back.
		s.log().ErrorContext(ctx, "can't compare a target's render", "fleet", id.Fleet, "site", id.Site, "cluster", id.Cluster, "err", err)
		res = ResultError
		w.Done()
	case err != nil:
		s.log().WarnContext(ctx, "checking a target for drift failed; will retry", "fleet", id.Fleet, "site", id.Site, "cluster", id.Cluster, "err", err)
		res = ResultError
		w.Later(ErrorRetry)
	case !locked:
		res = ResultDeferred
		w.Later(LockRetry)
	case after > 0:
		w.Later(after)
	default:
		w.Done()
	}
	s.Metrics.ran(res)
	return res
}

// check is one run for id, holding its lock. A positive duration means
// try again after it (the cooldown).
func (s *Service) check(ctx context.Context, id render.TargetID) (Result, time.Duration, error) {
	prev, err := s.Reports.Previous(ctx, id)
	if err != nil {
		return "", 0, err
	}
	now := s.now()
	var since time.Time
	if prev.Found {
		if wait := s.minInterval() - now.Sub(prev.ComputedAt); wait > 0 {
			return ResultDeferred, wait, nil
		}
		since = prev.ComputedAt
	}
	p, err := s.Inputs.Probe(ctx, id, since)
	if errors.Is(err, render.ErrNotFound) {
		return ResultSkipped, 0, nil
	}
	if err != nil {
		return "", 0, err
	}
	if input := InputDigest(p.Render, p.Agents); prev.Found && prev.Engine == EngineVersion && prev.InputDigest == input {
		if err = s.Reports.Touch(ctx, id, now); err != nil {
			return "", 0, err
		}
		s.detected(prev, p, now)
		return ResultUnchanged, 0, nil
	}

	stored, res, err := s.compute(ctx, id, p, now)
	if errors.Is(err, render.ErrNotFound) {
		return ResultSkipped, 0, nil
	}
	if err != nil {
		return "", 0, err
	}
	changed, err := s.Reports.Put(ctx, stored)
	if err != nil {
		return "", 0, err
	}
	s.detected(prev, p, now)
	if !changed {
		return ResultUnchanged, 0, nil
	}
	if err = s.Publisher.DriftChanged(ctx, id, stored.Digest, stored.Report.Layers); err != nil {
		// The report is stored; only a live update is missed.
		s.log().WarnContext(ctx, "announcing a drift report failed", "fleet", id.Fleet, "site", id.Site, "cluster", id.Cluster, "err", err)
	}
	return res, 0, nil
}

// compute builds id's report: empty for a render that isn't ok, otherwise
// by comparing its full input.
func (s *Service) compute(ctx context.Context, id render.TargetID, p Probe, now time.Time) (Stored, Result, error) {
	st, res := Stored{ComputedAt: now}, ResultChanged
	if p.Render.Status != render.StatusOK {
		st.Report, st.Status, res = Invalid(id, p.Render.Revision, p.Render.Digest), StatusDesiredInvalid, ResultInvalid
		st.InputDigest = InputDigest(p.Render, p.Agents)
	} else {
		l, err := s.Inputs.Load(ctx, id)
		if err != nil {
			return Stored{}, "", err
		}
		start := time.Now()
		r, err := Compare(ctx, Input{Target: id, Render: l.Render, Checklist: s.checklist(l.Render), View: l.View, Library: s.Library})
		if err != nil {
			return Stored{}, "", err
		}
		s.Metrics.computed(time.Since(start))
		// The digest of what was read, which may be newer than the probe.
		st.Report, st.Status, st.InputDigest = r, StatusOK, InputDigest(l.Render, l.Agents)
	}
	_, digest, err := st.Report.Encode()
	if err != nil {
		return Stored{}, "", err
	}
	st.Digest = digest
	return st, res, nil
}

// detected observes how long after the first change since the last run
// this run reflected it.
func (s *Service) detected(prev Previous, p Probe, now time.Time) {
	if !prev.Found {
		return // nothing to measure from
	}
	first, cause := p.ObservedSince, "observed"
	if p.Render.ChangedAt.After(prev.ComputedAt) && (first.IsZero() || p.Render.ChangedAt.Before(first)) {
		first, cause = p.Render.ChangedAt, "render"
	}
	if !first.IsZero() {
		s.Metrics.detected(cause, now.Sub(first))
	}
}

func (s *Service) minInterval() time.Duration {
	if s.MinInterval <= 0 {
		return DefaultMinInterval
	}
	return s.MinInterval
}

// checklist returns st prepared, from the cache by digest when it can; nil
// if it doesn't prepare (Compare then reports why).
func (s *Service) checklist(st render.Stored) *Checklist {
	s.mu.Lock()
	cl, ok := s.checklists[st.Digest]
	s.mu.Unlock()
	if ok {
		return cl
	}
	cl, err := Prepare(st)
	if err != nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.checklists == nil || len(s.checklists) >= maxChecklists {
		s.checklists = map[string]*Checklist{} // simplest bound; renders change rarely
	}
	s.checklists[st.Digest] = cl
	return cl
}
