package gitsync

import (
	"context"
	"log/slog"
	"time"

	"golang.org/x/sync/errgroup"
)

// Locker lets one replica at a time sync a fleet (store.DesiredGitSync).
type Locker interface {
	Lock(ctx context.Context, fleet string) (unlock func(), ok bool, err error)
}

// Runner syncs each configured fleet on its interval, or sooner when
// woken (the webhook), under the fleet's lock.
type Runner struct {
	locker  Locker
	log     *slog.Logger
	syncers map[string]*Syncer
	wake    map[string]chan struct{}
}

// NewRunner returns a Runner for the syncers, one per fleet.
func NewRunner(locker Locker, log *slog.Logger, syncers ...*Syncer) *Runner {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	r := &Runner{locker: locker, log: log, syncers: map[string]*Syncer{}, wake: map[string]chan struct{}{}}
	for _, s := range syncers {
		r.syncers[s.Cfg.Fleet] = s
		r.wake[s.Cfg.Fleet] = make(chan struct{}, 1)
	}
	return r
}

// Syncer returns the fleet's syncer, or nil when the fleet doesn't sync.
func (r *Runner) Syncer(fleet string) *Syncer { return r.syncers[fleet] }

// Wake asks for the fleet to sync now; it reports whether the fleet syncs.
func (r *Runner) Wake(fleet string) bool {
	c, ok := r.wake[fleet]
	if ok {
		select {
		case c <- struct{}{}:
		default: // a sync is already due
		}
	}
	return ok
}

// Run syncs every fleet until ctx ends.
func (r *Runner) Run(ctx context.Context) error {
	g, ctx := errgroup.WithContext(ctx)
	for fleet, s := range r.syncers {
		g.Go(func() error {
			r.loop(ctx, s, r.wake[fleet])
			return nil
		})
	}
	return g.Wait()
}

func (r *Runner) loop(ctx context.Context, s *Syncer, wake <-chan struct{}) {
	t := time.NewTicker(s.Cfg.Interval)
	defer t.Stop()
	for {
		r.Once(ctx, s.Cfg.Fleet)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-wake:
		}
	}
}

// Once syncs the fleet now if this replica gets its lock. Errors are
// recorded in the fleet's state and logged.
func (r *Runner) Once(ctx context.Context, fleet string) {
	s := r.syncers[fleet]
	if s == nil {
		return
	}
	unlock, ok, err := r.locker.Lock(ctx, fleet)
	if err != nil {
		r.log.WarnContext(ctx, "desired-state Git sync: taking the lock", "fleet", fleet, "err", err)
		return
	}
	if !ok {
		return // another replica is syncing this fleet
	}
	defer unlock()
	tctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	_ = s.Tick(tctx) // recorded and logged by Tick
}
