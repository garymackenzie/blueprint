package drift

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/garymackenzie/blueprint/internal/hub/invariants"
	"github.com/garymackenzie/blueprint/internal/hub/render"
)

// fakeInputs serves one target from a render and a fleet.
type fakeInputs struct {
	render   render.Stored
	fleet    *fleet
	versions []AgentVersion
	since    time.Time // ObservedSince
	err      error
	loads    int
}

func (f *fakeInputs) Probe(_ context.Context, id render.TargetID, _ time.Time) (Probe, error) {
	if f.err != nil {
		return Probe{}, f.err
	}
	if id != retail {
		return Probe{}, render.ErrNotFound
	}
	st := f.render
	st.Body = nil
	return Probe{Render: st, Agents: append([]AgentVersion(nil), f.versions...), ObservedSince: f.since}, nil
}

func (f *fakeInputs) Load(_ context.Context, _ render.TargetID) (Loaded, error) {
	f.loads++
	return Loaded{Render: f.render, View: f.fleet.view(), Agents: append([]AgentVersion(nil), f.versions...)}, nil
}

// fakeReports keeps one target's last run as the store would.
type fakeReports struct {
	prev    Previous
	stored  []Stored
	touched int
	err     error
}

func (f *fakeReports) Previous(context.Context, render.TargetID) (Previous, error) {
	return f.prev, f.err
}

func (f *fakeReports) Put(_ context.Context, s Stored) (bool, error) {
	changed := !f.prev.Found || f.prev.Digest != s.Digest || f.prev.Status != s.Status
	f.prev = Previous{Found: true, Status: s.Status, Engine: s.Report.Engine, InputDigest: s.InputDigest, Digest: s.Digest, ComputedAt: s.ComputedAt}
	f.stored = append(f.stored, s)
	return changed, nil
}

func (f *fakeReports) Touch(_ context.Context, _ render.TargetID, at time.Time) error {
	f.touched++
	f.prev.ComputedAt = at
	return nil
}

type fakeLocker struct {
	busy bool
	mu   sync.Mutex
}

func (l *fakeLocker) TryWithTarget(ctx context.Context, _ render.TargetID, fn func(context.Context) error) (bool, error) {
	if l.busy {
		return false, nil
	}
	l.mu.Lock() // one at a time, like the advisory lock
	defer l.mu.Unlock()
	return true, fn(ctx)
}

type fakePublisher struct {
	digests []string
	err     error
}

func (p *fakePublisher) DriftChanged(_ context.Context, _ render.TargetID, digest string, _ []LayerSummary) error {
	p.digests = append(p.digests, digest)
	return p.err
}

type fakeWork struct {
	id    render.TargetID
	done  bool
	later time.Duration
}

func (w *fakeWork) Target() render.TargetID { return w.id }
func (w *fakeWork) Done()                   { w.done = true }
func (w *fakeWork) Later(d time.Duration)   { w.later = d }

type serviceFixture struct {
	svc     *Service
	in      *fakeInputs
	reports *fakeReports
	locker  *fakeLocker
	pub     *fakePublisher
	metrics *Metrics
	now     time.Time
}

func newServiceFixture(t *testing.T) *serviceFixture {
	t.Helper()
	f := &serviceFixture{
		in: &fakeInputs{render: retailRender(t), fleet: retailFleet(t), versions: []AgentVersion{
			{ID: clusterID, Generation: 1, StateHash: "01", Synced: true},
		}},
		reports: &fakeReports{}, locker: &fakeLocker{}, pub: &fakePublisher{},
		metrics: NewMetrics(prometheus.NewRegistry()),
		now:     time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC),
	}
	f.svc = &Service{
		Inputs: f.in, Reports: f.reports, Locker: f.locker, Publisher: f.pub,
		Library: invariants.Builtin(), Metrics: f.metrics, Now: func() time.Time { return f.now },
	}
	return f
}

// run handles one request for id and checks how its work was settled.
func (f *serviceFixture) run(t *testing.T, id render.TargetID, want Result, later time.Duration) {
	t.Helper()
	w := &fakeWork{id: id}
	if got := f.svc.Handle(context.Background(), w); got != want {
		t.Fatalf("result %q, want %q", got, want)
	}
	if w.later != later || w.done != (later == 0) {
		t.Fatalf("work settled done=%v later=%v; want later=%v", w.done, w.later, later)
	}
}

func TestServiceRuns(t *testing.T) {
	t.Parallel()
	f := newServiceFixture(t)

	f.run(t, retail, ResultChanged, 0)
	if len(f.pub.digests) != 1 || f.in.loads != 1 || f.reports.stored[0].Digest != f.pub.digests[0] {
		t.Fatalf("first run: published %v, loads %d", f.pub.digests, f.in.loads)
	}
	if s := f.reports.stored[0]; s.Status != StatusOK || s.InputDigest == "" || !s.ComputedAt.Equal(f.now) {
		t.Errorf("stored %+v", s)
	}

	// Within the minimum interval: delayed until it's up, never dropped.
	f.now = f.now.Add(4 * time.Second)
	f.run(t, retail, ResultDeferred, 6*time.Second)

	// Unchanged input: no load, no compare, only computed_at moves.
	f.now = f.now.Add(6 * time.Second)
	f.run(t, retail, ResultUnchanged, 0)
	if f.in.loads != 1 || f.reports.touched != 1 || len(f.pub.digests) != 1 {
		t.Fatalf("unchanged input: loads %d, touched %d, published %d", f.in.loads, f.reports.touched, len(f.pub.digests))
	}

	// A new generation that changes nothing compared: stored, not announced.
	f.now = f.now.Add(time.Minute)
	f.in.versions[0].Generation, f.in.since = 2, f.now.Add(-3*time.Second)
	f.run(t, retail, ResultUnchanged, 0)
	if f.in.loads != 2 || len(f.pub.digests) != 1 {
		t.Fatalf("same report: loads %d, published %d", f.in.loads, len(f.pub.digests))
	}

	// Drift: a new report, announced.
	f.now = f.now.Add(time.Minute)
	f.in.versions[0].Generation = 3
	f.in.fleet.edit(clusterID, "Deployment", "pos", "pos-api", func(b map[string]any) {
		b["spec"].(map[string]any)["replicas"] = json.Number("9")
	})
	f.run(t, retail, ResultChanged, 0)
	if len(f.pub.digests) != 2 || f.pub.digests[1] == f.pub.digests[0] {
		t.Fatalf("drift: published %v", f.pub.digests)
	}
	if n := testutil.CollectAndCount(f.metrics.detection); n != 1 {
		t.Errorf("detection latency series: %d", n)
	}
	if got := testutil.ToFloat64(f.metrics.runs.WithLabelValues("changed")); got != 2 {
		t.Errorf("changed runs = %v", got)
	}

	// The desired state stops rendering: an empty report, announced.
	f.now = f.now.Add(time.Minute)
	f.in.render.Status, f.in.render.Body, f.in.render.Revision = render.StatusInvalid, nil, 8
	f.run(t, retail, ResultInvalid, 0)
	if last := f.reports.stored[len(f.reports.stored)-1]; last.Status != StatusDesiredInvalid || len(last.Report.Entries) != 0 {
		t.Errorf("invalid: stored %+v", last)
	}
	f.now = f.now.Add(time.Minute)
	f.run(t, retail, ResultUnchanged, 0) // and stays so without work
}

func TestServiceRetriesAndSkips(t *testing.T) {
	t.Parallel()
	other := render.TargetID{Fleet: "retail", Site: "nowhere"}
	tests := []struct {
		name  string
		setup func(*serviceFixture)
		id    render.TargetID
		want  Result
		later time.Duration
	}{
		{"nothing rendered", func(*serviceFixture) {}, other, ResultSkipped, 0},
		{"another replica holds it", func(f *serviceFixture) { f.locker.busy = true }, retail, ResultDeferred, LockRetry},
		{"store down", func(f *serviceFixture) { f.reports.err = errors.New("connection refused") }, retail, ResultError, ErrorRetry},
		{"inputs down", func(f *serviceFixture) { f.in.err = errors.New("connection refused") }, retail, ResultError, ErrorRetry},
		{"garbled render: not retried", func(f *serviceFixture) { f.in.render.Body = json.RawMessage(`{"items":7}`) }, retail, ResultError, 0},
		{"announcing fails: still stored", func(f *serviceFixture) { f.pub.err = errors.New("no NATS") }, retail, ResultChanged, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newServiceFixture(t)
			tt.setup(f)
			f.run(t, tt.id, tt.want, tt.later)
		})
	}
}

func TestServiceKeepsChecklists(t *testing.T) {
	t.Parallel()
	f := newServiceFixture(t)
	st := retailRender(t)
	first := f.svc.checklist(st)
	if first == nil || f.svc.checklist(st) != first {
		t.Fatal("the checklist isn't kept by digest")
	}
	bad := st
	bad.Digest, bad.Body = "other", json.RawMessage(`{"items":7}`)
	if f.svc.checklist(bad) != nil {
		t.Error("an unpreparable render gave a checklist")
	}
	for i := range maxChecklists {
		f.svc.checklists[string(rune(i))] = first
	}
	other := withBody(t, st, func(*render.Rendered) {})
	other.Digest = "new"
	f.svc.checklist(other)
	if len(f.svc.checklists) != 1 {
		t.Errorf("%d checklists kept, want the cache bounded", len(f.svc.checklists))
	}
}

// Run hands queued work to its workers until cancelled.
func TestServiceRunDrainsTheQueue(t *testing.T) {
	t.Parallel()
	f := newServiceFixture(t)
	q := NewQueue()
	q.Metrics = f.metrics
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.svc.Run(ctx, q, 2) }()
	q.Enqueue(retail)
	deadline := time.After(10 * time.Second)
	for {
		f.locker.mu.Lock()
		n := len(f.reports.stored)
		f.locker.mu.Unlock()
		if n == 1 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("the queued target was never checked")
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
}
