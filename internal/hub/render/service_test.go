package render

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/garymackenzie/blueprint/pkg/desired"
)

type fakeRevisions struct {
	mu   sync.Mutex
	revs map[string]Revision
}

func (f *fakeRevisions) Head(_ context.Context, fleet string) (Revision, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.revs[fleet]
	if !ok {
		return Revision{}, ErrNoRevision
	}
	return r, nil
}

type fakeTargets struct {
	mu      sync.Mutex
	targets []desired.Target
	err     error
}

func (f *fakeTargets) Targets(context.Context, string) ([]desired.Target, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.targets), f.err
}

func (f *fakeTargets) Target(_ context.Context, id TargetID) (desired.Target, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, t := range f.targets {
		if t.Site == id.Site && t.Cluster == id.Cluster {
			return t, nil
		}
	}
	return desired.Target{}, ErrNotFound
}

// memStore is an in-memory Store.
type memStore struct {
	mu   sync.Mutex
	rows map[TargetID]Result
	err  error
}

func (m *memStore) Put(_ context.Context, fleet string, _ int64, results []Result, complete bool) ([]Result, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return nil, m.err
	}
	if m.rows == nil {
		m.rows = map[TargetID]Result{}
	}
	var changed []Result
	keep := map[TargetID]bool{}
	for _, r := range results {
		keep[r.ID] = true
		if old, ok := m.rows[r.ID]; !ok || old.Digest != r.Digest || old.Status != r.Status {
			changed = append(changed, r)
		}
		m.rows[r.ID] = r
	}
	if complete {
		for id := range m.rows {
			if id.Fleet == fleet && !keep[id] {
				delete(m.rows, id)
			}
		}
	}
	return changed, nil
}

func (m *memStore) Get(_ context.Context, id TargetID) (Stored, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.rows[id]
	if !ok {
		return Stored{}, ErrNotFound
	}
	return Stored{Result: r}, nil
}

func (m *memStore) Digests(_ context.Context, fleet string) (map[TargetID]Result, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[TargetID]Result{}
	for id, r := range m.rows {
		if id.Fleet == fleet {
			out[id] = r
		}
	}
	return out, nil
}

type fakePublisher struct {
	mu    sync.Mutex
	calls [][]string
	err   error
}

func (p *fakePublisher) Rendered(_ context.Context, changed []Result) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	var ids []string
	for _, r := range changed {
		ids = append(ids, r.ID.Site+"/"+r.ID.Cluster)
	}
	slices.Sort(ids)
	p.calls = append(p.calls, ids)
	return p.err
}

func (p *fakePublisher) all() [][]string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.calls)
}

func newService(t testing.TB) (*Service, *fakeTargets, *fakePublisher) {
	t.Helper()
	set := loadDir(t, "testdata/layers")
	targets := &fakeTargets{targets: []desired.Target{
		{Site: "site-a", Cluster: "c1", SiteLabels: map[string]string{"tier": "edge"}},
		{Site: "site-a", SiteLabels: map[string]string{"tier": "edge"}},
		{Site: "site-x", Cluster: "c1", SiteLabels: map[string]string{"tier": "edge"}},
		{Site: "site-bad"},
	}}
	pub := &fakePublisher{}
	return &Service{
		Revisions: &fakeRevisions{revs: map[string]Revision{"lab": {ID: 7, Set: set}}},
		Targets:   targets, Store: &memStore{}, Publisher: pub,
	}, targets, pub
}

func TestRenderFleet(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, targets, pub := newService(t)

	st, err := s.RenderFleet(ctx, "lab")
	if err != nil {
		t.Fatal(err)
	}
	if st != (Stats{Revision: 7, Targets: 4, Invalid: 1, Changed: 4}) {
		t.Errorf("first render = %+v", st)
	}
	stored, err := s.Store.Get(ctx, TargetID{Fleet: "lab", Site: "site-bad"})
	if err != nil || stored.Status != StatusInvalid {
		t.Errorf("site-bad = %+v, %v", stored, err)
	}

	// Nothing changed: nothing announced.
	if st, err = s.RenderFleet(ctx, "lab"); err != nil || st.Changed != 0 {
		t.Errorf("second render = %+v, %v", st, err)
	}

	// site-x loses its labels and site-a's cluster goes away: only site-x
	// changes, and site-a/c1 is no longer stored.
	targets.mu.Lock()
	targets.targets = []desired.Target{targets.targets[1], {Site: "site-x", Cluster: "c1"}, targets.targets[3]}
	targets.mu.Unlock()
	if st, err = s.RenderFleet(ctx, "lab"); err != nil || st.Changed != 1 {
		t.Errorf("after a label change = %+v, %v", st, err)
	}
	if _, err = s.Store.Get(ctx, TargetID{Fleet: "lab", Site: "site-a", Cluster: "c1"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("a removed cluster's render is still stored: %v", err)
	}
	want := [][]string{{"site-a/", "site-a/c1", "site-bad/", "site-x/c1"}, {"site-x/c1"}}
	if diff := cmp.Diff(want, pub.all()); diff != "" {
		t.Errorf("announced (-want +got):\n%s", diff)
	}
}

func TestRenderFleetErrors(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	boom := errors.New("boom")
	for name, breakIt := range map[string]func(*Service){
		"no revision": func(s *Service) { s.Revisions = &fakeRevisions{} },
		"targets":     func(s *Service) { s.Targets.(*fakeTargets).err = boom },
		"store":       func(s *Service) { s.Store.(*memStore).err = boom },
		"publisher":   func(s *Service) { s.Publisher.(*fakePublisher).err = boom },
	} {
		s, _, _ := newService(t)
		breakIt(s)
		if _, err := s.RenderFleet(ctx, "lab"); err == nil {
			t.Errorf("%s: no error", name)
		} else if name == "no revision" && !errors.Is(err, ErrNoRevision) {
			t.Errorf("no revision: %v", err)
		}
	}
}

func TestExplain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _, _ := newService(t)
	steps, err := s.Explain(ctx, TargetID{Fleet: "lab", Site: "site-a", Cluster: "c1"}, desired.Path{"kubernetes", "version"})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, st := range steps {
		got = append(got, string(st.Action)+" "+st.Scope)
	}
	want := []string{"set Global", "override Group edge", "override Cluster site-a/c1"}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("explain (-want +got):\n%s", diff)
	}
	if _, err = s.Explain(ctx, TargetID{Fleet: "lab", Site: "nowhere"}, desired.Path{"os"}); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown target: %v", err)
	}
	if _, err = s.Explain(ctx, TargetID{Fleet: "other", Site: "site-a"}, desired.Path{"os"}); !errors.Is(err, ErrNoRevision) {
		t.Errorf("fleet with no revision: %v", err)
	}
}

func TestRunRendersOnHeadAtOnceAndDebouncesInventory(t *testing.T) {
	t.Parallel()
	s, _, pub := newService(t)
	s.Debounce = 200 * time.Millisecond
	s.Log = slog.New(slog.DiscardHandler)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	triggers := make(chan Trigger)
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, triggers) }()

	waitFor := func(n int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for len(pub.all()) < n && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if got := len(pub.all()); got != n {
			t.Fatalf("%d announcements, want %d", got, n)
		}
	}
	start := time.Now()
	triggers <- Trigger{Fleet: "lab", Cause: CauseHead}
	waitFor(1)
	if took := time.Since(start); took >= s.Debounce {
		t.Errorf("a head change waited %v", took)
	}
	// A burst of inventory changes renders once, after the debounce.
	// Emptying the store makes that render announce every target.
	s.Store.(*memStore).mu.Lock()
	s.Store.(*memStore).rows = nil
	s.Store.(*memStore).mu.Unlock()
	for range 5 {
		triggers <- Trigger{Fleet: "lab", Cause: CauseInventory}
	}
	triggers <- Trigger{Fleet: "none", Cause: CauseInventory} // no revision: logged, nothing else
	if n := len(pub.all()); n != 1 {
		t.Fatalf("inventory changes rendered before the debounce: %d", n)
	}
	waitFor(2)
	if took := time.Since(start); took < s.Debounce {
		t.Errorf("inventory changes rendered after %v, before the %v debounce", took, s.Debounce)
	}
	time.Sleep(s.Debounce) // a second render would show by now
	waitFor(2)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("Run = %v", err)
	}

	// A closed channel ends Run cleanly; a failing render is logged.
	s.Store.(*memStore).err = errors.New("boom")
	closed := make(chan Trigger, 1)
	closed <- Trigger{Fleet: "lab", Cause: CauseHead}
	close(closed)
	if err := s.Run(context.Background(), closed); err != nil {
		t.Errorf("Run on a closed channel = %v", err)
	}
}

// BenchmarkRenderFleet renders a 20k-cluster fleet into an in-memory store:
// the retail examples plus 20 regional groups and 500 site documents, over
// 10k sites with two clusters each (#31: "renders 20k clusters in a
// reasonable time"). Results are recorded in docs/footprint.md.
func BenchmarkRenderFleet(b *testing.B) {
	retail := loadDir(b, "../../../examples/desired/retail")
	docs := slices.Clone(retail.Docs)
	for g := range 20 {
		docs = append(docs, desired.Doc{
			APIVersion: desired.APIVersion, Kind: desired.KindGroup, Priority: 30 + g,
			Metadata: desired.Metadata{Fleet: "retail", Name: fmt.Sprintf("country-%02d", g)},
			Selector: &desired.Selector{MatchLabels: map[string]string{"country": fmt.Sprintf("c%02d", g)}},
			Spec:     desired.Spec{OS: &desired.OS{Sysctls: map[string]*desired.Sysctl{fmt.Sprintf("net.c%02d", g): {Value: "1"}}}},
		})
	}
	for i := range 500 {
		docs = append(docs, desired.Doc{
			APIVersion: desired.APIVersion, Kind: desired.KindSite,
			Metadata: desired.Metadata{Fleet: "retail", Name: fmt.Sprintf("site-%05d", i*20)},
			Spec:     desired.Spec{OS: &desired.OS{Packages: map[string]*desired.Package{"tcpdump": {}}}},
		})
	}
	var targets []desired.Target
	regions := []string{"asia", "europe", "americas"}
	for i := range 10000 {
		labels := map[string]string{"region": regions[i%3], "country": fmt.Sprintf("c%02d", i%20), "k8s": []string{"k3s", "rke2"}[i%2]}
		for _, c := range []string{"edge-1", "edge-2"} {
			targets = append(targets, desired.Target{Site: fmt.Sprintf("site-%05d", i), Cluster: c, SiteLabels: labels})
		}
	}
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		set, probs := desired.NewSet(slices.Clone(docs))
		if probs.Err() != nil {
			b.Fatal(probs)
		}
		s := &Service{
			Revisions: &fakeRevisions{revs: map[string]Revision{"retail": {ID: int64(i + 1), Set: set}}},
			Targets:   &fakeTargets{targets: targets}, Store: &memStore{}, Publisher: &fakePublisher{},
		}
		st, err := s.RenderFleet(context.Background(), "retail")
		if err != nil || st.Targets != 20000 || st.Invalid != 0 {
			b.Fatalf("%+v %v", st, err)
		}
		b.ReportMetric(float64(len(slices.Collect(maps.Keys(s.renderers["retail"].r.memo)))), "chains")
	}
}

// BenchmarkRenderTarget is one render with no memo: the cost of a target
// whose chain no other target shares (a site or cluster document of its own).
func BenchmarkRenderTarget(b *testing.B) {
	set := loadDir(b, "../../../examples/desired/retail")
	t := desired.Target{Site: "site-0042", Cluster: "edge-1", SiteLabels: map[string]string{"region": "asia", "k8s": "k3s"}}
	b.ReportAllocs()
	for b.Loop() {
		if r := Render(set, t); r.Status != StatusOK {
			b.Fatal(r.Problems)
		}
	}
}
