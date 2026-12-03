package drift

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/garymackenzie/blueprint/internal/hub/render"
)

func next(t *testing.T, q *Queue) Work {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	w, err := q.Next(ctx)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	return w
}

func empty(t *testing.T, q *Queue) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if w, err := q.Next(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("queue not empty: %v, %v", w, err)
	}
}

func TestQueueCollapsesAndNeverDrops(t *testing.T) {
	t.Parallel()
	m := NewMetrics(prometheus.NewRegistry())
	q := NewQueue()
	q.Metrics = m
	a, b := render.TargetID{Fleet: "f", Site: "a"}, render.TargetID{Fleet: "f", Site: "b"}

	for range 100 {
		q.Enqueue(a)
	}
	q.Enqueue(b)
	if got := testutil.ToFloat64(m.Pending); got != 2 {
		t.Fatalf("pending = %v, want 2", got)
	}
	wa := next(t, q)
	wb := next(t, q)
	if wa.Target() != a || wb.Target() != b {
		t.Fatalf("order: %v, %v", wa.Target(), wb.Target())
	}
	empty(t, q)

	// Triggered while running: queued again once done, once.
	q.Enqueue(a)
	q.Enqueue(a)
	empty(t, q)
	wa.Done()
	wa.Done() // settling twice is harmless
	if again := next(t, q); again.Target() != a {
		t.Fatalf("got %v, want a again", again.Target())
	} else {
		again.Done()
	}
	wb.Done()
	empty(t, q)
	if got := testutil.ToFloat64(m.Pending); got != 0 {
		t.Fatalf("pending = %v, want 0", got)
	}

	// Later: back after the delay; triggers meanwhile collapse into it.
	q.Enqueue(a)
	w := next(t, q)
	w.Later(30 * time.Millisecond)
	q.Enqueue(a)
	if got := testutil.ToFloat64(m.Pending); got != 1 {
		t.Fatalf("pending while delayed = %v, want 1", got)
	}
	start := time.Now()
	if w = next(t, q); w.Target() != a || time.Since(start) < 20*time.Millisecond {
		t.Fatalf("delayed work back after %v", time.Since(start))
	}
	w.Done()
	empty(t, q)
}

func TestQueueWakesEveryWorker(t *testing.T) {
	t.Parallel()
	q := NewQueue()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := make(chan render.TargetID, 3)
	for range 3 {
		go func() {
			w, err := q.Next(ctx)
			if err == nil {
				got <- w.Target() // held, not settled, so each worker takes one
			}
		}()
	}
	for _, s := range []string{"a", "b", "c"} {
		q.Enqueue(render.TargetID{Fleet: "f", Site: s})
	}
	seen := map[string]bool{}
	for range 3 {
		select {
		case id := <-got:
			seen[id.Site] = true
		case <-time.After(5 * time.Second):
			t.Fatalf("only %v handed out", seen)
		}
	}
	if len(seen) != 3 {
		t.Fatalf("handed out %v", seen)
	}
}
