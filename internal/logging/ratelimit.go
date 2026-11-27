package logging

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// RateLimit wraps h so that at most burst records are emitted at once, refilled
// at perSecond. Excess records are dropped and counted; the next record that
// gets through carries a dropped_logs attribute. This keeps a crash-looping
// dependency from flooding the journal and wearing out an SD card (PLAN §3.9).
//
// Records at slog.LevelError and above are never dropped.
func RateLimit(h slog.Handler, perSecond float64, burst int) slog.Handler {
	return &rateLimited{inner: h, st: &bucket{
		rate:   perSecond,
		burst:  float64(burst),
		tokens: float64(burst),
		last:   time.Now(),
		now:    time.Now,
	}}
}

type bucket struct {
	mu      sync.Mutex
	rate    float64
	burst   float64
	tokens  float64
	last    time.Time
	dropped uint64
	now     func() time.Time
}

// take reports whether a record may be emitted, and how many were dropped
// since the last one that was.
func (b *bucket) take(force bool) (ok bool, dropped uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	b.tokens = min(b.burst, b.tokens+now.Sub(b.last).Seconds()*b.rate)
	b.last = now
	if b.tokens < 1 && !force {
		b.dropped++
		return false, 0
	}
	if b.tokens >= 1 {
		b.tokens--
	}
	dropped, b.dropped = b.dropped, 0
	return true, dropped
}

type rateLimited struct {
	inner slog.Handler
	st    *bucket // shared across WithAttrs/WithGroup derivatives
}

func (r *rateLimited) Enabled(ctx context.Context, l slog.Level) bool {
	return r.inner.Enabled(ctx, l)
}

func (r *rateLimited) Handle(ctx context.Context, rec slog.Record) error {
	ok, dropped := r.st.take(rec.Level >= slog.LevelError)
	if !ok {
		return nil
	}
	if dropped > 0 {
		rec = rec.Clone()
		rec.AddAttrs(slog.Uint64("dropped_logs", dropped))
	}
	return r.inner.Handle(ctx, rec)
}

func (r *rateLimited) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &rateLimited{inner: r.inner.WithAttrs(attrs), st: r.st}
}

func (r *rateLimited) WithGroup(name string) slog.Handler {
	return &rateLimited{inner: r.inner.WithGroup(name), st: r.st}
}
