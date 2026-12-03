package app

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	agentv1 "github.com/garymackenzie/blueprint/api/gen/go/blueprint/agent/v1alpha1"
	"github.com/garymackenzie/blueprint/internal/hub/drift"
	"github.com/garymackenzie/blueprint/internal/hub/render"
)

type fakeSweepStore struct {
	locked             bool
	lockErr, dueErr    error
	due                []render.TargetID
	checkedBefore      time.Time
	deleted, unlocked  int
	ensured            time.Time
	cutoff             time.Time
	ensureErr, dropErr error
	dropped            []string
}

func (f *fakeSweepStore) LockSweep(context.Context) (func(), bool, error) {
	if f.lockErr != nil || f.locked {
		return nil, false, f.lockErr
	}
	return func() { f.unlocked++ }, true, nil
}

func (f *fakeSweepStore) DeleteGone(context.Context) (int64, error) { f.deleted++; return 1, nil }

func (f *fakeSweepStore) Due(_ context.Context, _ int, before time.Time) ([]render.TargetID, error) {
	f.checkedBefore = before
	return f.due, f.dueErr
}

func (f *fakeSweepStore) EnsureHistoryPartitions(_ context.Context, now time.Time, _ int) error {
	f.ensured = now
	return f.ensureErr
}

func (f *fakeSweepStore) DropHistoryBefore(_ context.Context, cutoff time.Time) ([]string, error) {
	f.cutoff = cutoff
	return f.dropped, f.dropErr
}

func testEngine(st *fakeSweepStore) *driftEngine {
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	return &driftEngine{
		store: st, queue: drift.NewQueue(), history: 3, log: slog.New(slog.DiscardHandler),
		now: func() time.Time { return now }, pending: map[render.TargetID]struct{}{},
	}
}

// drain takes everything queued, in order.
func drain(t *testing.T, q *drift.Queue) []render.TargetID {
	t.Helper()
	var out []render.TargetID
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		w, err := q.Next(ctx)
		cancel()
		if err != nil {
			return out
		}
		out = append(out, w.Target())
		w.Done()
	}
}

func TestDriftEngineCoalesces(t *testing.T) {
	t.Parallel()
	d := testEngine(&fakeSweepStore{})
	ctx := context.Background()
	node := &agentv1.Identity{Fleet: "f", Site: "s", Cluster: "c", Node: "n1"}
	for range 50 {
		d.agentChanged(ctx, node)
	}
	d.agentChanged(ctx, &agentv1.Identity{Fleet: "f", Site: "s", Cluster: "c"})
	pub := renderedToDrift{next: logPublisher{log: d.log}, mark: d.mark}
	if err := pub.Rendered(ctx, []render.Result{{ID: render.TargetID{Fleet: "f", Site: "loose"}}}); err != nil {
		t.Fatal(err)
	}
	if got := drain(t, d.queue); len(got) != 0 {
		t.Fatalf("queued before the flush: %v", got)
	}
	d.flush(ctx)
	got := map[render.TargetID]bool{}
	for _, id := range drain(t, d.queue) {
		got[id] = true
	}
	want := map[render.TargetID]bool{{Fleet: "f", Site: "s", Cluster: "c"}: true, {Fleet: "f", Site: "loose"}: true}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("queued (-want +got):\n%s", diff)
	}
}

func TestDriftEngineSweep(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	due := []render.TargetID{{Fleet: "f", Site: "a"}, {Fleet: "f", Site: "b", Cluster: "c"}}

	st := &fakeSweepStore{due: due}
	d := testEngine(st)
	d.sweep(ctx)
	if diff := cmp.Diff(due, drain(t, d.queue)); diff != "" {
		t.Errorf("swept (-want +got):\n%s", diff)
	}
	if st.deleted != 1 || st.unlocked != 1 || !st.checkedBefore.Equal(d.now().Add(-driftSweepEvery)) {
		t.Errorf("sweep: %+v", st)
	}

	for name, st := range map[string]*fakeSweepStore{
		"another replica sweeps": {locked: true, due: due},
		"lock fails":             {lockErr: errors.New("down"), due: due},
		"listing fails":          {dueErr: errors.New("down"), due: due},
	} {
		d := testEngine(st)
		d.sweep(ctx)
		if got := drain(t, d.queue); len(got) != 0 {
			t.Errorf("%s: queued %v", name, got)
		}
	}
}

func TestDriftEngineHousekeeping(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := &fakeSweepStore{dropped: []string{"drift_history_y2026m08"}}
	d := testEngine(st)
	d.housekeeping(ctx)
	if !st.ensured.Equal(d.now()) || !st.cutoff.Equal(time.Date(2026, 9, 3, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("housekeeping: ensured %v, cutoff %v", st.ensured, st.cutoff)
	}
	// Failures are logged, not fatal.
	testEngine(&fakeSweepStore{ensureErr: errors.New("x"), dropErr: errors.New("y")}).housekeeping(ctx)
}
