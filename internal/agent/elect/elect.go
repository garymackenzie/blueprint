// Package elect picks one leader among a cluster agent's replicas with a
// Kubernetes Lease (ADR-0019 §4). Only the leader runs the tunnel and the
// site relay: the replicas share one identity, so two of them connected
// would keep replacing each other at the hub and race each other's key
// renewals.
//
// It is hand-written on a small client interface (implemented on the
// dynamic client) because client-go's leaderelection links every typed
// Kubernetes API into the agent (docs/dependencies.md).
package elect

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"time"
)

// Defaults (ADR-0019 §4).
const (
	DefaultDuration = 15 * time.Second
	DefaultRenew    = 10 * time.Second
	DefaultRetry    = 2 * time.Second
)

// Errors a LeaseClient returns.
var (
	errLeadReturned = errors.New("the leader's work returned")
	ErrNotFound     = errors.New("lease not found")
	// ErrConflict means the lease changed (or exists) since it was read.
	ErrConflict = errors.New("lease changed concurrently")
)

// Lease is the part of a coordination.k8s.io/v1 Lease the elector uses.
type Lease struct {
	Holder          string
	Duration        time.Duration
	AcquireTime     time.Time
	RenewTime       time.Time
	Transitions     int32
	ResourceVersion string
}

// LeaseClient reads and writes one Lease.
type LeaseClient interface {
	Get(ctx context.Context) (Lease, error)
	// Create fails with ErrConflict if the lease exists.
	Create(ctx context.Context, l Lease) (Lease, error)
	// Update fails with ErrConflict if l.ResourceVersion is stale.
	Update(ctx context.Context, l Lease) (Lease, error)
}

// Elector runs a function while this replica holds the lease.
type Elector struct {
	Client LeaseClient
	// Identity names this replica in the lease (its pod name).
	Identity string
	// Duration is how long a lease lasts without renewal (default 15s);
	// Renew how often the leader renews it (default 10s); Retry how often
	// others try to take it (default 2s).
	Duration, Renew, Retry time.Duration
	Log                    *slog.Logger
	Now                    func() time.Time

	// What this replica last saw of the lease, and when it saw it change:
	// expiry is judged by this replica's clock, so clock skew between
	// nodes doesn't matter.
	seen     Lease
	seenAt   time.Time
	seenOnce bool
}

func (e *Elector) defaults() {
	if e.Duration <= 0 {
		e.Duration = DefaultDuration
	}
	if e.Renew <= 0 || e.Renew >= e.Duration {
		e.Renew = e.Duration * 2 / 3
	}
	if e.Retry <= 0 {
		e.Retry = DefaultRetry
	}
	if e.Log == nil {
		e.Log = slog.New(slog.DiscardHandler)
	}
	if e.Now == nil {
		e.Now = time.Now
	}
}

// Run takes part in the election until ctx ends. Whenever this replica
// becomes leader it runs lead with a context that ends when leadership is
// lost; lead must return then. On return, the lease is released so another
// replica takes over at once.
func (e *Elector) Run(ctx context.Context, lead func(ctx context.Context) error) error {
	e.defaults()
	for {
		if err := e.waitForLease(ctx); err != nil {
			return nil //nolint:nilerr // stopping
		}
		e.Log.InfoContext(ctx, "elected leader", "identity", e.Identity)
		lctx, lose := context.WithCancel(ctx)
		done := make(chan struct{})
		var leadErr error
		go func() { defer close(done); leadErr = lead(lctx) }() // owned by Run: lose ends it, and Run waits
		err := e.hold(lctx, done)
		lose()
		<-done
		if err == nil {
			err = leadErr
		}
		if ctx.Err() != nil {
			e.release(ctx)
			return nil //nolint:nilerr // stopping: losing the lease on shutdown isn't a failure
		}
		e.Log.WarnContext(ctx, "leadership lost", "identity", e.Identity, "err", err)
	}
}

// waitForLease tries to take the lease every Retry (with jitter) until it
// succeeds or ctx ends.
func (e *Elector) waitForLease(ctx context.Context) error {
	for {
		if ok, err := e.tryAcquireOrRenew(ctx); ok {
			return nil
		} else if err != nil {
			e.Log.DebugContext(ctx, "lease not taken", "err", err)
		}
		t := time.NewTimer(e.Retry + time.Duration(rand.Int64N(int64(e.Retry)/2+1))) //nolint:gosec // jitter
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

// hold renews the lease every Renew until a renewal hasn't succeeded for
// longer than the lease lasts minus a margin, lead returns, or ctx ends.
func (e *Elector) hold(ctx context.Context, done <-chan struct{}) error {
	last := e.Now()
	deadline := e.Duration - (e.Duration-e.Renew)/2 // give up before others may take it
	t := time.NewTicker(e.Renew / 2)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-done:
			return errLeadReturned
		case <-t.C:
		}
		if e.Now().Sub(last) < e.Renew/2 {
			continue
		}
		rctx, cancel := context.WithTimeout(ctx, e.Renew/2)
		ok, err := e.tryAcquireOrRenew(rctx)
		cancel()
		if ok {
			last = e.Now()
			continue
		}
		if e.Now().Sub(last) > deadline {
			return fmt.Errorf("lease not renewed for %s: %w", e.Now().Sub(last).Round(time.Millisecond), err)
		}
	}
}

// tryAcquireOrRenew takes or renews the lease if it is free, expired or
// ours. It reports whether this replica holds it.
func (e *Elector) tryAcquireOrRenew(ctx context.Context) (bool, error) {
	now := e.Now()
	l, err := e.Client.Get(ctx)
	if errors.Is(err, ErrNotFound) {
		_, err = e.Client.Create(ctx, Lease{Holder: e.Identity, Duration: e.Duration, AcquireTime: now, RenewTime: now})
		return err == nil, err
	}
	if err != nil {
		return false, err
	}
	if !e.seenOnce || l.Holder != e.seen.Holder || !l.RenewTime.Equal(e.seen.RenewTime) {
		e.seen, e.seenAt, e.seenOnce = l, now, true
	}
	held := l.Holder != "" && l.Holder != e.Identity
	if held && now.Sub(e.seenAt) < l.Duration {
		return false, nil // someone else holds a live lease
	}
	next := l
	next.Duration, next.RenewTime = e.Duration, now
	if l.Holder != e.Identity {
		next.Holder, next.AcquireTime = e.Identity, now
		next.Transitions = l.Transitions + 1
	}
	if _, err = e.Client.Update(ctx, next); err != nil {
		return false, err
	}
	return true, nil
}

// release gives the lease up so another replica needn't wait for it to
// expire.
func (e *Elector) release(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), e.Retry) // Run's context has ended
	defer cancel()
	l, err := e.Client.Get(ctx)
	if err != nil || l.Holder != e.Identity {
		return
	}
	l.Holder, l.RenewTime = "", e.Now()
	if _, err = e.Client.Update(ctx, l); err != nil {
		e.Log.DebugContext(ctx, "releasing the lease", "err", err)
	}
}
